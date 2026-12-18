package main

// Offline: Meta and Kaggle are stand-ins, nothing is posted.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGraphErrors(t *testing.T) {
	for _, c := range []struct {
		status, code, sub int
		kind              string
	}{
		{400, 190, 463, "auth"}, {400, 190, 0, "auth"}, {400, 102, 0, "auth"}, {400, 10, 0, "perm"}, {403, 200, 0, "perm"},
		{400, 4, 0, "limit"}, {400, 17, 0, "limit"}, {400, 32, 0, "limit"}, {400, 613, 0, "limit"}, {400, 80002, 0, "limit"},
		{400, 9, 2207042, "limit"}, {400, 368, 0, "blocked"}, {400, 1, 0, "transient"}, {500, 0, 0, "transient"}, {400, 100, 0, ""},
	} {
		e := &GraphError{Status: c.status, Code: c.code, Subcode: c.sub}
		if e.Kind() != c.kind {
			t.Errorf("code %d/%d = %q, want %q", c.code, c.sub, e.Kind(), c.kind)
		}
	}

	// a real HTTP round trip: Meta's error body is parsed, the token never appears in the error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-App-Usage", `{"call_count":95,"total_cputime":3,"total_time":4}`)
		w.WriteHeader(400)
		w.Write([]byte(`{"error":{"message":"Error validating access token","type":"OAuthException","code":190,"error_subcode":463}}`))
	}))
	_, err := igOnce("GET", srv.URL+"/me", "SECRETTOKEN", nil, nil)
	if errKind(err) != "auth" || strings.Contains(err.Error(), "SECRETTOKEN") || !strings.Contains(err.Error(), "Connect") {
		t.Errorf("auth error: %v", err)
	}
	if appUsage.Load() != 95 {
		t.Errorf("usage header: %d", appUsage.Load())
	}
	srv.Close()
	_, err = igOnce("GET", srv.URL+"/me", "SECRETTOKEN", nil, nil) // server gone: network error
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("network error leaks token: %v", err)
	}
	appUsage.Store(0)
}

func TestBackoffAndJitter(t *testing.T) {
	for try := range 3 {
		base := time.Second << try
		for range 200 {
			if d := backoff(try, time.Second); d < base || d > base+base/2 {
				t.Fatalf("backoff(%d) = %v", try, d)
			}
		}
	}
	for range 200 {
		if d := postJitter(); d < 0 || d >= 10*time.Minute {
			t.Fatalf("jitter %v", d)
		}
	}
}

func TestKaggleHint(t *testing.T) {
	for in, want := range map[string]string{
		"401 Client Error: Unauthorized for url":      "kaggle auth login",
		"403 Client Error: Forbidden for url":         "phone-verify",
		"429 Client Error: Too Many Requests for url": "rate limit",
		"something else": "",
	} {
		got := kaggleHint(errors.New(in)).Error()
		if want == "" && got != in || !strings.Contains(got, want) || hasAny(strings.ToLower(got), quotaWords) {
			t.Errorf("%q -> %q", in, got)
		}
	}
	if kaggleHint(nil) != nil {
		t.Error("nil error got a hint")
	}
}

func TestPreflight(t *testing.T) {
	src := ROOT
	ROOT = t.TempDir()
	oldIG := ig
	defer func() { ROOT, ig = src, oldIG }()
	must(t, os.MkdirAll(filepath.Join(ROOT, "products", "lamp"), 0o755))
	must(t, os.WriteFile(filepath.Join(ROOT, "products", "lamp", "account.json"), []byte(`{"ig_user_id":"1784"}`), 0o644))
	con, err := db("")
	must(t, err)
	defer con.Close()
	acc, err := account("lamp")
	must(t, err)
	if acc.MaxPerDay != 3 {
		t.Fatalf("default cap %d", acc.MaxPerDay)
	}
	job := map[string]any{"id": "j1"}
	con.Exec("insert into jobs(id, product, caption, status) values('j1','lamp','new clip','ready')")

	used, limErr, recent := 0, error(nil), []any{}
	posts := 0
	ig = func(method, endpoint, token string, q, f url.Values) (map[string]any, error) {
		if method != "GET" {
			posts++
		}
		switch {
		case strings.HasSuffix(endpoint, "/content_publishing_limit"):
			return map[string]any{"data": []any{map[string]any{"quota_usage": float64(used), "config": map[string]any{"quota_total": float64(50)}}}}, limErr
		case strings.HasSuffix(endpoint, "/media"):
			return map[string]any{"data": recent}, nil
		}
		return nil, errors.New("unexpected " + endpoint)
	}
	check := func(want string) {
		t.Helper()
		why, err := preflight(con, acc, "tok", job, "new clip")
		must(t, err)
		if (want == "") != (why == "") || !strings.Contains(why, want) {
			t.Errorf("preflight = %q, want %q", why, want)
		}
	}
	check("")
	used = 50
	check("publishing limit is used")
	used = 0
	appUsage.Store(92)
	check("usage at 92%")
	appUsage.Store(0)
	check("on hold") // the usage spike paused the account for an hour
	kvDel(con, "ig_hold:1784")

	limErr = &GraphError{Status: 400, Code: 4}
	check("rate/posting limit")
	check("on hold")
	kvDel(con, "ig_hold:1784")
	limErr = &GraphError{Status: 400, Code: 190}
	check("Connect")
	if h := getHold(con, "1784"); h == nil || !h.Auth {
		t.Errorf("auth error did not hold for reconnect: %v", h)
	}
	kvDel(con, "ig_hold:1784")
	limErr = nil

	recent = []any{map[string]any{"id": "m9", "caption": "new clip "}}
	check("already on Instagram")
	if r, _ := rowOf(con, "select status, media_id from jobs where id='j1'"); str(r["status"]) != "posted" || str(r["media_id"]) != "m9" {
		t.Errorf("duplicate not marked posted: %v", r)
	}
	recent = nil

	now := time.Now().Format("2006-01-02T15:04:05")
	for _, id := range []string{"p1", "p2"} {
		con.Exec("insert into jobs(id, product, status, posted_at) values(?, 'lamp', 'posted', ?)", id, now)
	}
	check("max_posts_per_day 3") // j1 + p1 + p2 posted in the last 24 h
	if posts != 0 {
		t.Errorf("preflight made %d write calls", posts)
	}
}
