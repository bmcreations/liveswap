package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

// loupeClient is the extension's only way into loupe: HTTP with the shared
// token. The caller's agent and session headers go through, so a claim the
// agent holds stays theirs.
type loupeClient struct {
	base, token string
	secret      string // the proxy secret registration hands loupe; see register
	tunnel      string // the tunnel listener's URL, registered as tunnelUrl; "" when it is off
	hc          *http.Client
	slow        *http.Client // install and launch, which take longer than a shot; bounded by their context
}

func newLoupeClient(base, token string) *loupeClient {
	tr := &http.Transport{}
	if u, err := url.Parse(base); err == nil {
		h := u.Hostname()
		if h == "localhost" || net.ParseIP(h).IsLoopback() {
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
	}
	return &loupeClient{base: base, token: token, hc: &http.Client{Transport: tr, Timeout: 30 * time.Second},
		slow: &http.Client{Transport: tr, Timeout: 10 * time.Minute}}
}

var passHeaders = []string{"X-Loupe-Agent", "X-Loupe-Session"}

// post sends body to path and returns the answer, or a statusError for anything but 2xx.
func (c *loupeClient) post(ctx context.Context, path string, q url.Values, contentType string, body io.Reader, from http.Header) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path+"?"+q.Encode(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for _, h := range passHeaders {
		if v := from.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := c.slow.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, &statusError{path, resp.StatusCode, string(bytes.TrimSpace(b))}
	}
	return b, nil
}

// install sends file to /api/install: an APK on Android (allowTest, as Android Studio's Run builds
// are testOnly), a zipped .app on a simulator.
func (c *loupeClient) install(ctx context.Context, target, platform, file string, from http.Header) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	q := url.Values{"target": {target}}
	if platform == "android" {
		q.Set("allowTest", "1")
	}
	_, err = c.post(ctx, "/api/install", q, "application/octet-stream", f, from)
	return err
}

// input sends one /api/input action and returns loupe's answer.
func (c *loupeClient) input(ctx context.Context, target string, action map[string]any, from http.Header) (map[string]any, error) {
	body, _ := json.Marshal(action)
	b, err := c.post(ctx, "/api/input", url.Values{"target": {target}}, "application/json", bytes.NewReader(body), from)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	json.Unmarshal(b, &out)
	if ok, isBool := out["ok"].(bool); isBool && !ok {
		return out, fmt.Errorf("/api/input %v: %s", action["action"], bytes.TrimSpace(b))
	}
	return out, nil
}

func (c *loupeClient) get(path string, q url.Values, from http.Header) ([]byte, error) {
	req, err := http.NewRequest("GET", c.base+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for _, h := range passHeaders {
		if v := from.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, &statusError{path, resp.StatusCode, string(bytes.TrimSpace(b))}
	}
	return b, nil
}

type statusError struct {
	path   string
	status int
	body   string
}

func (e *statusError) Error() string { return fmt.Sprintf("%s: %d %s", e.path, e.status, e.body) }

var pngSig = []byte("\x89PNG\r\n\x1a\n")

func (c *loupeClient) screenshot(target string, from http.Header) ([]byte, error) {
	b, err := c.get("/api/screenshot", url.Values{"target": {target}}, from)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(b, pngSig) {
		return nil, fmt.Errorf("/api/screenshot: not a PNG")
	}
	return b, nil
}

func (c *loupeClient) ui(target string, from http.Header) (json.RawMessage, error) {
	b, err := c.get("/api/ui", url.Values{"target": {target}, "interactive": {"1"}}, from)
	// A physical iPhone has no tree to read: 501 is an absent tree, not a failed readback.
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotImplemented {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !json.Valid(b) {
		return nil, fmt.Errorf("/api/ui: not JSON")
	}
	return b, nil
}

// register tells loupe where this extension listens and that a launch may
// name it in "with", so loupe asks /launch-spec what to load into the app.
// With a proxy secret, loupe sends it as X-Loupe-Proxy-Secret on every call
// it passes through /api/ext/<name>/, in place of the caller's credentials.
func (c *loupeClient) register(listen, name string) error {
	return c.registerCtx(context.Background(), listen, name)
}

func (c *loupeClient) registerCtx(ctx context.Context, listen, name string) error {
	m := map[string]any{"name": name, "url": "http://" + listen, "label": name, "launch": true}
	if c.secret != "" {
		m["proxySecret"] = c.secret
	}
	if c.tunnel != "" {
		// loupe tunnels this port to a Revyl simulator for a "revyl-ios" launch, never a port
		// from the launch-spec answer. An older loupe ignores the field.
		m["tunnelUrl"] = c.tunnel
	}
	body, _ := json.Marshal(m)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/extensions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return &statusError{"/api/extensions", resp.StatusCode, string(bytes.TrimSpace(b))}
	}
	return nil
}

// deregister removes this extension from loupe, so a launch stops naming it
// as soon as it stops. A 404 (never registered, or expired) is not an error.
func (c *loupeClient) deregister(name string) error {
	req, err := http.NewRequest(http.MethodDelete, c.base+"/api/extensions?"+url.Values{"name": {name}}.Encode(), nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := c.hc.Do(req.WithContext(ctx))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 && resp.StatusCode != 404 {
		return &statusError{"/api/extensions", resp.StatusCode, string(bytes.TrimSpace(b))}
	}
	return nil
}

// keepRegistered registers every registerEvery, inside loupe's 90s expiry, so
// a loupe restart or a missed renewal heals on its own. The caller registers
// once first. It stops when ctx is done, abandoning a registration in flight,
// so nothing re-registers after a deregister that follows.
func (c *loupeClient) keepRegistered(ctx context.Context, listen, name string, logf func(string, ...any)) {
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(registerEvery):
		}
		if err := c.registerCtx(ctx, listen, name); err != nil {
			if ctx.Err() != nil {
				return
			}
			if !failing {
				logf("liveswap: registering with loupe: %v", err)
			}
			failing = true
		} else if failing {
			logf("liveswap: registered with loupe")
			failing = false
		}
	}
}

var registerEvery = 30 * time.Second
