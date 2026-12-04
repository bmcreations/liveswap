package main

import (
	"log"
	"os"
	"sync"
	"syscall"
	"time"
)

// toolHolder keeps the files a patch build loads mapped in this process. The iOS builder names
// them (its notice's toolchainFiles): swift-frontend, clang, ld, their libraries and the module
// files the plan reads. After 10-20 s with no build, swift-frontend otherwise maps ~6400 pages of
// them back in and a 250 ms build takes 750 ms; a process holding them mapped keeps it at 250 ms
// after 5 minutes idle. The mappings are read-only and shared, so they cost file pages the system
// already caches, not memory of their own.
type toolHolder struct {
	mu   sync.Mutex
	maps map[string][]byte
	logf func(string, ...any)
}

func newToolHolder() *toolHolder {
	return &toolHolder{maps: map[string][]byte{}, logf: log.Printf}
}

// hold maps the files in list that are not mapped yet, touching each page once, and unmaps the
// ones list no longer names. A file that can't be mapped is skipped.
func (h *toolHolder) hold(list []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	start := time.Now()
	want := map[string]bool{}
	added, bytes := 0, 0
	page := os.Getpagesize()
	for _, p := range list {
		want[p] = true
		if _, ok := h.maps[p]; ok {
			continue
		}
		b, err := mapFile(p)
		if err != nil || b == nil {
			continue
		}
		touch(b, page)
		h.maps[p] = b
		added++
		bytes += len(b)
	}
	dropped := 0
	for p, b := range h.maps {
		if !want[p] {
			syscall.Munmap(b)
			delete(h.maps, p)
			dropped++
		}
	}
	if added > 0 || dropped > 0 {
		total := 0
		for _, b := range h.maps {
			total += len(b)
		}
		h.logf("liveswap: holding %d toolchain files, %d MB (mapped %d, %d MB, in %d ms; dropped %d)",
			len(h.maps), total>>20, added, bytes>>20, time.Since(start).Milliseconds(), dropped)
	}
}

func (h *toolHolder) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.maps)
}

// touch reads one byte of each page, so each page is mapped into this process. It must not be
// inlined: inlined into hold, its unused sum let the compiler drop the loads, and the pages
// stayed unmapped.
//
//go:noinline
func touch(b []byte, page int) (sum byte) {
	for i := 0; i < len(b); i += page {
		sum += b[i]
	}
	return sum
}

func mapFile(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return nil, err
	}
	return syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
}

// toolchainFiles removes the builder's toolchainFiles from a notice, which the app and the
// /apply response don't need, and returns them; ok is false when the notice had none.
func toolchainFiles(notice map[string]any) (files []string, ok bool) {
	v, ok := notice["toolchainFiles"]
	if !ok {
		return nil, false
	}
	delete(notice, "toolchainFiles")
	l, _ := v.([]any)
	for _, x := range l {
		if p, isStr := x.(string); isStr && p != "" {
			files = append(files, p)
		}
	}
	return files, true
}

// holdToolchain asks the builder for its saved plan's toolchain files (LIVESWAP_PREWARM=toolchain,
// which builds nothing); execBuild hands them to the holder. Run when the extension starts, so the
// first apply after a long idle is warm; a build that makes a new plan hands over its own list.
func (s *Server) holdToolchain() {
	if s.holder == nil {
		return
	}
	// In project mode nothing is known until the first /apply names the project; that apply runs
	// this again once it has.
	sp, ok := s.currentSpec(nil)
	if !ok {
		return
	}
	s.buildMu.Lock()
	br, err := s.execBuild(s.stopCtx(), sp, nil, s.cfg.BuildTimeout, "LIVESWAP_PREWARM=toolchain")
	s.buildMu.Unlock()
	if err != nil {
		log.Printf("liveswap: toolchain files: %v: %s", err, tail(br.output, 300))
	}
}
