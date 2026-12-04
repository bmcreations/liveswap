// Command liveswap is a loupe extension: one call applies a code patch to a
// running debug app, waits for the app to redraw, and returns a screenshot and
// the UI tree. It serves the liveswap protocol the debug apps already poll
// (/next, /seq, /patches/, /report, no token) and reaches loupe only over HTTP.
// /publish, /apply and /shots/ need loupe's token, or the proxy secret liveswap
// registers and loupe sends on the calls it passes through /api/ext/<name>/.
//
// It imports nothing from loupe's internal packages.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	var c Config
	flag.StringVar(&c.Addr, "addr", "127.0.0.1:18492", "listen address; loopback only (see loupe's docs/extensions.md, Security model); the app polls this")
	flag.StringVar(&c.LoupeURL, "loupe", "https://localhost:18456", "loupe base URL")
	flag.StringVar(&c.Token, "token", "", "loupe token (default LOUPE_TOKEN, then ~/Library/Caches/loupe/token)")
	flag.StringVar(&c.BuildCmd, "build-cmd", "", "shell command that builds a patch, run for every apply; /apply's project (?project= or X-Loupe-Cwd) is then ignored. "+
		"Default: none, and each /apply names the app's project directory, from which liveswap picks the iOS or Android builder")
	flag.StringVar(&c.BuildDir, "build-dir", ".", "working directory of -build-cmd (the app repo)")
	flag.StringVar(&c.DataDir, "data-dir", "", "where patches and screenshots live (default ~/Library/Caches/loupe/liveswap)")
	flag.StringVar(&c.SrcDir, "src", "", "directory holding ios/ and android/ (default: the source dir this binary was built from)")
	flag.DurationVar(&c.BuildTimeout, "build-timeout", 180*time.Second, "build timeout")
	flag.DurationVar(&c.ReportTimeout, "report-timeout", 20*time.Second, "how long to wait for the app's report")
	flag.DurationVar(&c.PollWindow, "poll-window", 5*time.Second, "an app that has not polled /next within this is not polling")
	flag.DurationVar(&c.SettleTimeout, "settle-timeout", 2500*time.Millisecond, "after the report, screenshot until the screen is still or this passes; 0 takes one shot")
	flag.DurationVar(&c.SettleQuiet, "settle-quiet", 100*time.Millisecond, "still means no change for this long; 0 means two equal shots in a row. A shot slower than this settles on two equal shots either way")
	flag.BoolVar(&c.SettleTrace, "settle-trace", false, "record each settle shot's time and whether it changed in the response and applies.jsonl, and shoot to -settle-timeout (bench only)")
	flag.StringVar(&c.Name, "name", "liveswap", "name to register with loupe: a launch names it in \"with\", and it is the Android socket. Two liveswap servers on one loupe need two names")
	flag.BoolVar(&c.Fallback, "rebuild-fallback", os.Getenv("LIVESWAP_REBUILD_FALLBACK") != "0", "when the builder refuses an edit a patch can't carry, build the whole app, install it and relaunch it through loupe (default on; LIVESWAP_REBUILD_FALLBACK=0 or /apply?fallback=0 turns it off)")
	flag.DurationVar(&c.RebuildTimeout, "rebuild-timeout", 20*time.Minute, "timeout for the fallback's full build")
	flag.BoolVar(&c.IOSDevice, "ios-device", os.Getenv("LIVESWAP_IOS_DEVICE") != "0", "load liveswap into launches on a physical iPhone, which reads patches from a folder in the app's container through loupe (false, or LIVESWAP_IOS_DEVICE=0, declines those launches)")
	flag.BoolVar(&c.Revyl, "revyl", os.Getenv("LIVESWAP_REVYL") != "0", "open a second loopback listener for apps on Revyl cloud iOS simulators, which loupe tunnels to; it serves only /seq, /next, /report and /patches/ "+
		"(false, or LIVESWAP_REVYL=0, opens none and declines revyl-ios launches)")
	flag.DurationVar(&c.DevicePoll, "device-poll", 250*time.Millisecond, "how often to read a phone app's reports file while a report is due")
	flag.DurationVar(&c.RelaunchTimeout, "relaunch-timeout", 2*time.Minute, "how long the fallback waits for the relaunched app's first report")
	flag.Parse()

	if c.DataDir == "" {
		home, _ := os.UserHomeDir()
		c.DataDir = filepath.Join(home, "Library", "Caches", "loupe", "liveswap")
	}
	if c.Token == "" {
		c.Token = os.Getenv("LOUPE_TOKEN")
	}
	if c.Token == "" {
		home, _ := os.UserHomeDir()
		if b, err := os.ReadFile(filepath.Join(home, "Library", "Caches", "loupe", "token")); err == nil {
			c.Token = strings.TrimSpace(string(b))
		}
	}
	if c.Token == "" {
		log.Printf("liveswap: no loupe token loaded; /apply, /publish and /shots/ will reject every request")
	}
	secret, err := newProxySecret()
	if err != nil {
		log.Fatal(err)
	}
	c.ProxySecret = secret
	// Listen before registering: loupe may send /launch-spec as soon as it knows the address.
	ln, err := net.Listen("tcp", c.Addr)
	if err != nil {
		log.Fatal(err)
	}
	c.Addr = ln.Addr().String()
	s, err := NewServer(c)
	if err != nil {
		log.Fatal(err)
	}
	go s.holdToolchain()
	mode := "project mode: each /apply names the app's project"
	if c.BuildCmd != "" {
		mode = "build command: " + c.BuildCmd
	}
	log.Printf("liveswap: %s listening on %s, seq %d, loupe %s, data %s, %s, rebuild fallback %v", c.Name, c.Addr, s.currentSeq(), c.LoupeURL, c.DataDir, mode, c.Fallback)
	if u := s.tunnelURL(); u != "" {
		log.Printf("liveswap: Revyl tunnel listener on %s (/seq, /next, /report and /patches/ only)", u)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		// loupe sends SIGKILL 10 s after SIGTERM; leave on our own terms before that.
		time.AfterFunc(9*time.Second, func() {
			log.Printf("liveswap: shutdown is taking too long; exiting")
			os.Exit(1)
		})
	}()
	if err := serve(ctx, s, ln, log.Printf); err != nil {
		log.Fatal(err)
	}
	log.Printf("liveswap: stopped")
}

// newProxySecret is a fresh secret for this process: 32 random bytes, base64url without padding,
// which matches loupe's [A-Za-z0-9_-]{32,128}.
func newProxySecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("liveswap: making the proxy secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// serve registers with loupe, serves on ln (and on the tunnel listener, with -revyl) until ctx is
// done, then shuts down: it stops renewing the registration, removes it from loupe, kills running
// builds and what they left running for the project, and closes both listeners. A loupe that is down at start is logged and retried; liveswap
// serves anyway, so an app already polling keeps working.
func serve(ctx context.Context, s *Server, ln net.Listener, logf func(string, ...any)) error {
	addr := ln.Addr().String()
	if err := s.loupe.register(addr, s.name()); err != nil {
		logf("liveswap: registering with loupe: %v; serving anyway and retrying every %s", err, registerEvery)
	} else {
		logf("liveswap: registered with loupe as %s", s.name())
	}
	regCtx, stopReg := context.WithCancel(context.Background())
	regDone := make(chan struct{})
	go func() {
		defer close(regDone)
		s.loupe.keepRegistered(regCtx, addr, s.name(), logf)
	}()
	srv := &http.Server{Handler: s.Handler()}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	var tsrv *http.Server
	if s.tunnel != nil {
		tsrv = &http.Server{Handler: s.TunnelHandler()}
		go func() {
			if err := tsrv.Serve(s.tunnel); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logf("liveswap: the Revyl tunnel listener stopped: %v", err)
			}
		}()
	}

	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
	}
	stopReg()
	<-regDone
	if derr := s.loupe.deregister(s.name()); derr != nil {
		logf("liveswap: deregistering from loupe: %v", derr)
	}
	s.close()
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, x := range []*http.Server{srv, tsrv} {
		if x != nil && x.Shutdown(sctx) != nil {
			x.Close() // an app's /next long poll holds its connection open
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
