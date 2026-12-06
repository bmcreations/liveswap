package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// The flag pill: when the person flags the app's screen to an agent in loupe, the app's own pill
// says "Sending to Claude…" once loupe has captured the screen, and turns into "Claude is making
// changes…" when the agent opens its transaction. Before the capture lands the app shows nothing,
// so the screenshot the agent gets has no pill on it. A loader that does not keep its pill up
// (pillStays) gets no flag pill: its settle and compare don't leave the pill's area out.

const (
	flagsPath = "/api/flags"
	// flagsWait is the flag watcher's long poll, inside loupe's 30 s cap.
	flagsWait = 25 * time.Second
	// flagSentMs is how long "Sending to <Agent>…" stays up when the agent does not start an edit.
	flagSentMs = 60000
)

var errFlagsOff = errors.New("loupe has no usable /api/flags route")

// flagRecord is the part of loupe's flag the pill needs.
type flagRecord struct {
	ID       uint64         `json:"id"`
	Target   string         `json:"target"`
	Kind     string         `json:"kind"`
	Rev      uint64         `json:"rev"`
	To       *flagRecipient `json:"to"`
	For      *flagRecipient `json:"for"`
	Watching bool           `json:"watching"`
	Start    struct {
		Pending bool `json:"pending"`
	} `json:"start"`
}

type flagRecipient struct {
	Agent   string `json:"agent"`
	Session string `json:"session"`
}

// flagsGet lists target's flags revised after rev. With wait it long-polls for one. It sends no
// agent or session headers, so loupe does not count liveswap as a session listening for flags.
// errFlagsOff means loupe has no flag route or answered something that isn't its flag list.
func (s *Server) flagsGet(ctx context.Context, target string, after uint64, wait bool) (uint64, []flagRecord, error) {
	q := url.Values{"target": {target}, "after": {strconv.FormatUint(after, 10)}}
	if wait {
		q.Set("waitMs", strconv.FormatInt(flagsWait.Milliseconds(), 10))
	}
	c := s.loupe
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+flagsPath+"?"+q.Encode(), nil)
	if err != nil {
		return 0, nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.slow.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil, errFlagsOff
	}
	if resp.StatusCode/100 != 2 {
		return 0, nil, &statusError{flagsPath, resp.StatusCode, string(b)}
	}
	var env struct {
		Rev   *uint64      `json:"rev"`
		Flags []flagRecord `json:"flags"`
	}
	if json.Unmarshal(b, &env) != nil || env.Rev == nil {
		return 0, nil, errFlagsOff
	}
	return *env.Rev, env.Flags, nil
}

// flagPillFor is the pill for f, or nil when f isn't a flag an agent is about to act on: an
// interrupt, a flag the person is still reproducing, one for no agent session, or one whose
// screen loupe has not captured yet.
func flagPillFor(f flagRecord, now int64) map[string]any {
	if f.Kind != "" || f.Watching || f.Start.Pending {
		return nil
	}
	r := f.To
	if r == nil || (r.Agent == "" && r.Session == "") {
		r = f.For
	}
	if r == nil || (r.Agent == "" && r.Session == "") {
		return nil
	}
	text := "Sending…"
	if r.Agent != "" {
		text = "Sending to " + agentName(r.Agent) + "…"
	}
	return map[string]any{"id": fmt.Sprintf("flag-%d", f.ID), "state": "working", "text": text,
		"expiresAt": now + flagSentMs, "accent": agentAccent(r.Agent)}
}

// runFlagWatch follows target's flags for st's app and shows the newest one sent to an agent. It
// starts from loupe's current revision, so flags from before the launch show nothing, and stops
// for good on a loupe without the route.
func (s *Server) runFlagWatch(ctx context.Context, st *targetLaunch, target string) {
	var rev uint64
	seeded := false
	for ctx.Err() == nil {
		r, flags, err := s.flagsGet(ctx, target, rev, seeded)
		if errors.Is(err, errFlagsOff) || ctx.Err() != nil {
			return
		}
		if err != nil {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
			continue
		}
		if !seeded || r < rev {
			// The first read, or a loupe that restarted and counts from 0 again: start from now.
			rev, seeded = r, true
			continue
		}
		rev = r
		s.showFlag(st, flags)
	}
}

// showFlag makes the newest flag in flags that is ready for its agent st's flag pill.
func (s *Server) showFlag(st *targetLaunch, flags []flagRecord) {
	now := time.Now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !st.pillStays {
		return
	}
	for i := len(flags) - 1; i >= 0; i-- {
		f := flags[i]
		if f.ID <= st.flagShown {
			continue
		}
		p := flagPillFor(f, now)
		if p == nil {
			continue
		}
		st.flagShown = f.ID
		st.flagPill = p
		s.showPillLocked(st)
		return
	}
}
