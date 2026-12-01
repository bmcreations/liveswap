package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRegisterAsksForLaunch(t *testing.T) {
	var got map[string]any
	var auth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/extensions" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"name":"liveswap"}`))
	}))
	defer ts.Close()
	if err := newLoupeClient(ts.URL, "tok").register("127.0.0.1:18492", "liveswap"); err != nil {
		t.Fatal(err)
	}
	if got["name"] != "liveswap" || got["url"] != "http://127.0.0.1:18492" || got["launch"] != true {
		t.Errorf("body = %v", got)
	}
	if auth != "Bearer tok" {
		t.Errorf("Authorization = %q", auth)
	}
}

func TestRegisterReportsRefusal(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad url", http.StatusBadRequest)
	}))
	defer ts.Close()
	if err := newLoupeClient(ts.URL, "").register("127.0.0.1:18492", "liveswap"); err == nil {
		t.Fatal("want an error for a 400")
	}
}
