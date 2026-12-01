// Command liveswap is a loupe extension: one call applies a code patch to a
// running debug app, waits for the app to redraw, and returns a screenshot and
// the UI tree. It serves the liveswap protocol the debug apps already poll
// (/next, /seq, /patches/, /report, no token) and reaches loupe only over HTTP.
// /publish, /apply and /shots/ need loupe's token.
//
// It imports nothing from loupe's internal packages.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	var c Config
	flag.StringVar(&c.Addr, "addr", "127.0.0.1:18492", "listen address; loopback only (see loupe's docs/extensions.md, Security model); the app polls this")
	flag.StringVar(&c.LoupeURL, "loupe", "https://localhost:18456", "loupe base URL")
	flag.StringVar(&c.Token, "token", "", "loupe token (default LOUPE_TOKEN, then ~/Library/Caches/loupe/token)")
	flag.StringVar(&c.BuildCmd, "build-cmd", "", "shell command that builds a patch (required); see docs/liveswap.md")
	flag.StringVar(&c.BuildDir, "build-dir", ".", "working directory of the build command (the app repo)")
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
	flag.DurationVar(&c.RelaunchTimeout, "relaunch-timeout", 2*time.Minute, "how long the fallback waits for the relaunched app's first report")
	flag.Parse()

	if c.BuildCmd == "" {
		fmt.Fprintln(os.Stderr, "liveswap: -build-cmd is required")
		os.Exit(2)
	}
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
	s, err := NewServer(c)
	if err != nil {
		log.Fatal(err)
	}
	go s.holdToolchain()
	go newLoupeClient(c.LoupeURL, c.Token).keepRegistered(c.Addr, c.Name, log.Printf)
	log.Printf("liveswap: %s listening on %s, seq %d, loupe %s, data %s, rebuild fallback %v", c.Name, c.Addr, s.currentSeq(), c.LoupeURL, c.DataDir, c.Fallback)
	log.Fatal(http.ListenAndServe(c.Addr, s.Handler()))
}
