package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
)

// targetLaunch is what liveswap keeps for one target (a simulator, a phone, an emulator): the last
// launch on it, what that app's loader said, the notice its /next serves and the pill it shows. A
// launch on one target never touches another's, so two apps on two targets each keep their own
// launch and an apply to either builds for its own app.
//
// The entry for target "" holds a launch loupe sent without a target, and the loaders that name
// neither a launch nor a target when no launch has one. All fields but pillWriting are under
// Server.mu.
type targetLaunch struct {
	target string
	rec    launchRecord // the last /launch-spec request for this target; Package "" before one
	id     string       // set on each /launch-spec answer; builds get it as LIVESWAP_LAUNCH

	applied   int64    // highest seq the app reported applied; builds get it as LIVESWAP_APPLIED
	weakCheck bool     // the app's last baseline said its loader checks weak symbols
	tokens    bool     // the app's last baseline said its loader has the redraw token read
	uuids     []string // the LC_UUIDs of the app's own images, from its last baseline report (iOS)
	uuidTrust string   // a launch whose app is taken as liveswap's build though its UUIDs differ (see bootstrapIOS)
	inAppPill bool     // the app's loader draws liveswap's pill: its baseline (iOS) or attach (Android) report said pill:true
	flagsFrom string   // the launch whose loader reported the flags above; "" before any report

	latest      map[string]any // the current notice; {"seq":0} until the first publish
	changed     chan struct{}  // closed and replaced on each publish and pill change
	inflight    int            // /next requests currently waiting
	lastPoll    time.Time      // when a /next last started or ended
	pollStarted time.Time      // when the latest /next began, or a phone's reports were last read

	pending     bool                // a fallback's build replaced the baseline but its app has not reported
	startWaiter chan map[string]any // the fallback waiting for a start report
	pumpStop    context.CancelFunc  // stops reading the reports of this launch on a phone

	pill        map[string]any     // what the loader should show; nil for none
	txPill      map[string]any     // the pill for the target's transaction (pillFor); nil for none
	flagPill    map[string]any     // "Sending to <Agent>…" for the newest flag sent to an agent; nil for none
	flagShown   uint64             // the newest flag id flagPill has shown, so a later revision of it shows nothing
	pillSeq     int64              // advanced each time what /next sends as the pill changes
	pillHeld    bool               // a change is on its way to the screen: /next sends no pill until settle ends
	pillStays   bool               // the loader keeps the pill up while a change lands and reports its area; never held
	pillArea    pillArea           // where that pill has been, which settle and the compare leave out
	watchTarget string             // the target whose transaction the watcher follows
	watchStop   context.CancelFunc // stops that watcher

	pillWrote   pillWrite  // the last pill.json written to a phone (writePill)
	pillWriting sync.Mutex // held while a pill.json is being written, so writes go one at a time
}

// pillWrite is the launch and pillSeq a pill.json was written for.
type pillWrite struct {
	launch string
	seq    int64
}

func newTargetLaunch(target string) *targetLaunch {
	return &targetLaunch{
		target:  target,
		latest:  map[string]any{"seq": float64(0)},
		changed: make(chan struct{}),
		pillSeq: time.Now().UnixMilli(), // above any seq a loader kept from an earlier run
	}
}

func (t *targetLaunch) launched() bool { return t.rec.Package != "" }

// entryLocked is target's entry, made empty when there is none.
func (s *Server) entryLocked(target string) *targetLaunch {
	if s.launches == nil {
		s.launches = map[string]*targetLaunch{}
	}
	e := s.launches[target]
	if e == nil {
		e = newTargetLaunch(target)
		s.launches[target] = e
	}
	return e
}

// newestLocked is the entry of the newest launch: where a loader that names neither a launch nor a
// target is taken to be, and where /publish without a target goes.
func (s *Server) newestLocked() *targetLaunch {
	return s.entryLocked(s.recent)
}

// targetEntry is the entry an apply, /begin or the pill for target uses: target's own once a
// launch was recorded on it, else the one for a launch loupe sent without a target, else target's.
func (s *Server) targetEntry(target string) *targetLaunch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.targetEntryLocked(target)
}

func (s *Server) targetEntryLocked(target string) *targetLaunch {
	if e := s.launches[target]; e != nil && e.launched() {
		return e
	}
	if e := s.launches[""]; e != nil && e.launched() {
		return e
	}
	if target == "" || !s.anyTargetLaunchedLocked() {
		// build-cmd mode with no launch: loaders that name nothing poll the default entry.
		return s.entryLocked(s.recent)
	}
	return s.entryLocked(target)
}

func (s *Server) anyTargetLaunchedLocked() bool {
	for t, e := range s.launches {
		if t != "" && e.launched() {
			return true
		}
	}
	return false
}

// launchedTargets lists the targets with a launch recorded, for a noLaunch answer.
func (s *Server) launchedTargets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for t, e := range s.launches {
		if t != "" && e.launched() {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// loaderEntry finds the launch an app polling /next or posting /report belongs to, or says why it
// belongs to none. launch is the LIVESWAP_LAUNCH an iOS loader sends; target is the loupe target id
// the Android runtime sends.
//   - A launch id finds the entry it was handed out for. An id no entry holds is an earlier launch
//     whose app is still running, such as one left on a simulator after a relaunch.
//   - A target finds its own entry. A target with no launch while others have one is an app left
//     attached on another device.
//   - An app that sends neither (an older loader or runtime, an app started by hand) is taken to
//     be the newest launch's, unless that launch is on a physical iPhone, which never uses HTTP.
//
// Without this, an app left running on another target takes that target's patches, and its report
// can answer another launch's apply.
//
// Android sends its target rather than a launch id because loupe asks /launch-spec, and so starts a
// new launch, even when it then finds the agent already attached to the running process; that
// process keeps the options it was attached with.
func (s *Server) loaderEntry(launch, target string) (*targetLaunch, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if launch != "" {
		anyID := false
		for _, e := range s.launches {
			if e.id == launch {
				return e, ""
			}
			anyID = anyID || e.id != ""
		}
		if anyID {
			return nil, "from launch " + launch + ", which is not the current launch on any target"
		}
	}
	if target != "" {
		if e := s.launches[target]; e != nil && (e.launched() || e.id != "") {
			return e, ""
		}
		if s.anyTargetLaunchedLocked() {
			return nil, "from target " + target + ", which has no launch through loupe with liveswap"
		}
		if e := s.launches[""]; e != nil {
			return e, ""
		}
		return s.newestLocked(), ""
	}
	e := s.newestLocked()
	if launch == "" && e.rec.Platform == "ios-device" {
		return nil, "over HTTP while the newest launch is on a physical iPhone"
	}
	return e, ""
}

// flagsCurrent says whether st's loader flags came from its current launch. Android is the
// exception: a launch that finds the runtime already attached keeps the running process, which
// reports nothing new, so its flags stay until the next attach report. Under s.mu.
func (t *targetLaunch) flagsCurrent() bool {
	return t.flagsFrom != "" && (t.flagsFrom == t.id || t.rec.Platform == "android")
}

// targetStatus answers GET /status for target: whether liveswap has a launch for it, and whether
// the app's loader there draws liveswap's in-app pill.
func (s *Server) targetStatus(target string) (attached, pill bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.launches[target]
	if target == "" || e == nil || !e.launched() {
		return false, false
	}
	return true, e.inAppPill && e.flagsCurrent()
}

// drawsFlagPill says whether the pill on target's screen also shows a flag sent to an agent. Only a
// loader that keeps its pill up (pillStays) gets the flag pill (flagpill.go).
func (s *Server) drawsFlagPill(target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.launches[target]
	return e != nil && e.pillStays
}

// staleLoader says why an app polling /next or posting /report is not one liveswap launched, or "".
func (s *Server) staleLoader(launch, target string) string {
	_, why := s.loaderEntry(launch, target)
	return why
}

// newLaunch marks that loupe is about to start a new app process on target and returns target's
// entry. The process runs the installed build with no patches, so the next build must not diff
// against the patches the previous process had: builders drop their saved state when
// LIVESWAP_LAUNCH changes. The loader's flags were the previous process's, so they go too.
func (s *Server) newLaunch(target string) *targetLaunch {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entryLocked(target)
	s.launchSeq++
	e.id = strconv.FormatInt(s.launchSeq, 10)
	s.recent = target
	return e
}

// currentLaunch is the newest launch's id.
func (s *Server) currentLaunch() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newestLocked().id
}

// launchID is e's launch id; a nil e is the newest launch.
func (s *Server) launchID(e *targetLaunch) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil {
		e = s.newestLocked()
	}
	return e.id
}

// launchRecorded is the newest launch's record.
func (s *Server) launchRecorded() (launchRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.newestLocked()
	return e.rec, e.launched()
}

// record is e's launch record; a nil e is the newest launch.
func (s *Server) record(e *targetLaunch) launchRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil {
		e = s.newestLocked()
	}
	return e.rec
}

// savedTarget is one entry of launches.json: the launch record, the launch id /launch-spec handed
// out for it and what that launch's loader said in its last baseline report, so a restarted
// liveswap keeps the builders' state and the loader's flags for each target's process.
type savedTarget struct {
	launchRecord
	Launch    string   `json:"launch,omitempty"`
	WeakCheck bool     `json:"weakCheck,omitempty"`
	Tokens    bool     `json:"tokens,omitempty"`
	UUIDs     []string `json:"uuids,omitempty"`
	InAppPill bool     `json:"inAppPill,omitempty"`
	PillStays bool     `json:"pillStays,omitempty"`
	PillSeq   int64    `json:"pillSeq,omitempty"`
}

type savedLaunches struct {
	Recent    string        `json:"recent"`
	LaunchSeq int64         `json:"launchSeq,omitempty"`
	Launches  []savedTarget `json:"launches"`
}

// saveLaunchesLocked writes launches.json.
func (s *Server) saveLaunchesLocked() {
	if s.cfg.DataDir == "" {
		return
	}
	out := savedLaunches{Recent: s.recent, LaunchSeq: s.launchSeq}
	for _, e := range s.launches {
		if !e.launched() {
			continue
		}
		t := savedTarget{launchRecord: e.rec, Launch: e.id, PillSeq: e.pillSeq}
		if e.flagsCurrent() {
			// A new launch's process has said nothing yet: its flags aren't the last one's.
			t.WeakCheck, t.Tokens, t.UUIDs, t.InAppPill = e.weakCheck, e.tokens, slices.Clone(e.uuids), e.inAppPill
			t.PillStays = e.pillStays
		}
		out.Launches = append(out.Launches, t)
	}
	sort.Slice(out.Launches, func(i, j int) bool { return out.Launches[i].Target < out.Launches[j].Target })
	b, _ := json.Marshal(out)
	os.WriteFile(filepath.Join(s.cfg.DataDir, "launches.json"), b, 0o644)
}

// loadLaunches reads launches.json, or else the launch.json and loader.json of a liveswap from
// before it kept a launch per target.
func (s *Server) loadLaunches() {
	b, err := os.ReadFile(filepath.Join(s.cfg.DataDir, "launches.json"))
	if err == nil {
		var in savedLaunches
		if json.Unmarshal(b, &in) != nil {
			return
		}
		s.launchSeq = in.LaunchSeq
		for _, l := range in.Launches {
			if l.Package == "" {
				continue
			}
			e := s.entryLocked(l.Target)
			e.rec, e.id = l.launchRecord, l.Launch
			e.weakCheck, e.tokens, e.uuids, e.inAppPill = l.WeakCheck, l.Tokens, l.UUIDs, l.InAppPill
			e.pillStays = l.PillStays
			if l.PillSeq > e.pillSeq {
				e.pillSeq = l.PillSeq
			}
			if l.WeakCheck || l.Tokens || len(l.UUIDs) > 0 || l.InAppPill || l.PillStays {
				e.flagsFrom = l.Launch
			}
		}
		if e := s.launches[in.Recent]; e != nil {
			s.recent = in.Recent
		}
		return
	}
	b, err = os.ReadFile(filepath.Join(s.cfg.DataDir, "launch.json"))
	if err != nil {
		return
	}
	var l savedTarget
	if json.Unmarshal(b, &l) != nil || l.Package == "" {
		return
	}
	e := s.entryLocked(l.Target)
	e.rec, e.id = l.launchRecord, l.Launch
	s.recent = l.Target
	b, err = os.ReadFile(filepath.Join(s.cfg.DataDir, "loader.json"))
	if err != nil {
		return
	}
	var st loaderState
	if json.Unmarshal(b, &st) != nil || st.Launch == "" || st.Launch != e.id {
		return
	}
	e.weakCheck, e.tokens, e.uuids = st.WeakCheck, st.Tokens, st.UUIDs
	e.flagsFrom = e.id
}

// loaderState is loader.json, from before launches.json: what the app's loader said in its last
// baseline report, for the launch it came from.
type loaderState struct {
	Launch    string   `json:"launch"`
	WeakCheck bool     `json:"weakCheck"`
	Tokens    bool     `json:"tokens"`
	UUIDs     []string `json:"uuids,omitempty"`
}
