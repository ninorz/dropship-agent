package main

// Web UI smoke test (no API keys, nothing posted). Runs on a temp copy of the project,
// so real products, secrets.json and state.db are never touched.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func copyTree(t *testing.T, src, dst string) {
	must(t, filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		r, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, r), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, r), b, 0o644)
	}))
}

func TestApp(t *testing.T) {
	src, tmp := ROOT, t.TempDir()
	for _, f := range []string{"index.html", "config.json"} {
		copyTree(t, filepath.Join(src, f), filepath.Join(tmp, f))
	}
	copyTree(t, filepath.Join(src, "kernel"), filepath.Join(tmp, "kernel"))
	must(t, os.Mkdir(filepath.Join(tmp, "products"), 0o755))
	ROOT = tmp
	oldGraph := graph
	defer func() { ROOT, graph = src, oldGraph; loadConfig() }()
	must(t, loadConfig())
	srv := httptest.NewServer(handler())
	defer srv.Close()

	req := func(method, path string, body any, ctype string) (int, []byte) {
		var rd io.Reader
		switch b := body.(type) {
		case nil:
		case []byte:
			rd = bytes.NewReader(b)
		default:
			j, _ := json.Marshal(b)
			rd = bytes.NewReader(j)
		}
		r, _ := http.NewRequest(method, srv.URL+path, rd)
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(r)
		must(t, err)
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == 302 {
			out = []byte(resp.Header.Get("Location"))
		}
		return resp.StatusCode, out
	}
	post := func(path string, body any) (int, []byte) { return req("POST", path, body, "application/json") }
	get := func(path string) (int, []byte) { return req("GET", path, nil, "") }
	getState := func() map[string]any {
		_, b := get("/api/state")
		var st map[string]any
		must(t, json.Unmarshal(b, &st))
		return st
	}
	expect := func(cond bool, what string, args ...any) {
		t.Helper()
		if !cond {
			t.Fatalf(what, args...)
		}
	}

	if c, _ := get("/"); c != 200 {
		t.Fatalf("GET / = %d", c)
	}
	// CSRF: a POST from another website is refused before anything is read or saved
	r, _ := http.NewRequest("POST", srv.URL+"/api/claudekey", strings.NewReader(`{"key": "http://evil/v1 m"}`))
	r.Header.Set("Origin", "http://evil.example")
	resp, err := http.DefaultClient.Do(r)
	must(t, err)
	resp.Body.Close()
	expect(resp.StatusCode == 403, "cross-site POST = %d", resp.StatusCode)
	sec, _ := loadSecrets()
	expect(sec.LLMBaseURL == "", "cross-site POST saved a key")

	c, _ := post("/api/product", map[string]any{"name": "Bad Name"})
	expect(c == 400, "bad name = %d", c)
	c, _ = post("/api/product", map[string]any{"name": "desk-lamp", "notes": "29 eur",
		"account": map[string]any{"ig_user_id": "1784", "post_times": "00:00, 19:00", "caption_suffix": "\n\nAI video"}})
	expect(c == 200, "save product = %d", c)
	c, _ = post("/api/product", map[string]any{"name": "x", "account": map[string]any{"ig_user_id": "1", "post_times": "25:99"}})
	expect(c == 400, "bad time = %d", c)
	_, err = os.Stat(filepath.Join(tmp, "products", "x"))
	expect(os.IsNotExist(err), "a refused product left a folder behind")

	_, err = sh("", FFMPEG, "-y", "-v", "error", "-f", "lavfi", "-i", "color=red:s=600x600", "-frames:v", "1", filepath.Join(tmp, "p.jpg"))
	must(t, err)
	c, _ = req("POST", "/api/photo?product=desk-lamp", []byte("not an image"), "image/jpeg")
	expect(c == 400, "fake photo = %d", c)
	jpg, _ := os.ReadFile(filepath.Join(tmp, "p.jpg"))
	c, _ = req("POST", "/api/photo?product=desk-lamp", jpg, "image/jpeg")
	expect(c == 200, "photo = %d", c)
	for _, p := range []string{"../agent.py", "config.json", "secrets.json", "..%2Fconfig.json"} {
		c, _ = get("/file?p=" + p)
		expect(c == 404, "/file?p=%s = %d", p, c)
	}
	c, _ = get("/file?p=products/desk-lamp/photo.jpg")
	expect(c == 200, "photo file = %d", c)

	// manual QC: "not approved" sends a review clip to rejected; approve re-burns the hook and makes it ready
	raw := filepath.Join(tmp, "out", "t", "c.mp4")
	must(t, os.MkdirAll(filepath.Dir(raw), 0o755))
	_, err = sh("", FFMPEG, "-y", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=512x768:d=5:r=24", "-pix_fmt", "yuv420p", raw)
	must(t, err)
	con, err := db("")
	must(t, err)
	_, err = con.Exec("insert into jobs(id,product,prompt,hook,caption,status,raw,note) values('desk-lamp-1','desk-lamp','p','Old hook','cap','review',?,'waiting')", raw)
	con.Close()
	must(t, err)
	c, b := post("/api/job", map[string]any{"id": "desk-lamp-1", "action": "reject"})
	expect(c == 200 && getState()["jobs"].([]any)[0].(map[string]any)["status"] == "rejected", "reject = %d %s", c, b)
	c, b = post("/api/job", map[string]any{"id": "desk-lamp-1", "action": "approve", "hook": "New hook", "caption": "c2"})
	expect(c == 200, "approve = %d %s", c, b)
	st := getState()
	j := st["jobs"].([]any)[0].(map[string]any)
	expect(j["status"] == "ready" && j["hook"] == "New hook" && j["video"] == "ready/desk-lamp/desk-lamp-1.mp4", "approved job = %v", j)
	c, _ = get("/file?p=" + j["video"].(string))
	expect(c == 200, "reel file = %d", c)
	times := st["products"].([]any)[0].(map[string]any)["account"].(map[string]any)["post_times"].([]any)
	expect(len(times) == 2 && times[0] == "00:00" && times[1] == "19:00", "post_times = %v", times)

	// background task: a dry-run post runs as a child process, one task at a time
	c, _ = post("/api/run", map[string]any{"cmd": "dry"})
	expect(c == 200, "run dry = %d", c)
	c, _ = post("/api/run", map[string]any{"cmd": "dry"})
	expect(c == 409, "second run = %d", c)
	for range 60 {
		if st = getState(); st["task"].(map[string]any)["name"] == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	logText, _ := json.Marshal(st["log"])
	expect(st["task"].(map[string]any)["name"] == nil && strings.Contains(string(logText), "would post"), "dry run log: %s", logText)
	c, _ = post("/api/run", map[string]any{"cmd": "rm"})
	expect(c == 400, "unknown command = %d", c)

	// Instagram login: app settings, redirect to Facebook with a state, forged callback refused, tokens never exposed
	_, b = post("/api/igapp", map[string]any{"app_id": "abc", "app_secret": "shh"})
	expect(strings.Contains(string(b), "digits"), "non-digit app id: %s", b) // refused before calling Meta
	_, b = post("/api/igapp", map[string]any{"app_id": "123"})
	expect(strings.Contains(string(b), "both"), "id without secret: %s", b)
	must(t, saveSecrets(Secrets{AppID: "123", AppSecret: "shh"})) // stands in for a pair Meta accepted
	expect(getState()["ig"].(map[string]any)["app_id"] == "123", "app id not in state")
	c, b = get("/auth/start")
	loc := string(b)
	expect(c == 302 && strings.HasPrefix(loc, "https://www.facebook.com/") && strings.Contains(loc, "state=") && strings.Contains(loc, "client_id=123"), "auth start: %d %s", c, loc)
	_, b = get("/auth/callback?state=forged&code=x")
	expect(strings.Contains(string(b), "expired"), "forged callback: %s", b)
	graph = func(path string, p url.Values) (map[string]any, error) {
		if path == "oauth/access_token" {
			if p.Has("fb_exchange_token") {
				return map[string]any{"access_token": "LONG"}, nil
			}
			return map[string]any{"access_token": "SHORT"}, nil
		}
		return map[string]any{"data": []any{
			map[string]any{"name": "Lamp Page", "access_token": "PAGETOKEN", "instagram_business_account": map[string]any{"id": "1784", "username": "lampshop"}},
			map[string]any{"name": "No IG page", "access_token": "x"}}}, nil
	}
	found, err := connect("code")
	must(t, err)
	expect(len(found) == 1 && found["1784"].Username == "lampshop", "connect found %v", found)
	_, b = get("/api/state")
	expect(strings.Contains(string(b), "lampshop") && !strings.Contains(string(b), "PAGETOKEN") && !strings.Contains(string(b), "shh"), "state leaks tokens: %s", b)
	sec, _ = loadSecrets()
	expect(sec.Accounts["1784"].Token == "PAGETOKEN", "page token not saved")

	// AI key: malformed refused before any network call; a saved key is never sent to the page; empty removes it
	_, b = post("/api/claudekey", map[string]any{"key": "hello"})
	expect(strings.Contains(string(b), "sk-ant-"), "bad key: %s", b)
	for _, c := range []struct{ in, key, base, model string }{
		{"sk-ant-x", "sk-ant-x", "", ""},
		{"sk-ant-x claude-sonnet-5-5", "sk-ant-x", "", "claude-sonnet-5-5"},
		{"nvapi-x", "nvapi-x", "https://integrate.api.nvidia.com/v1", "moonshotai/kimi-k3.1-pro"},
		{"sk-or-x", "sk-or-x", "https://openrouter.ai/api/v1", "openrouter/auto"},
		{"sk-x", "sk-x", "https://api.openai.com/v1", "gpt-4o"},
		{"http://localhost:11434/v1 llava", "", "http://localhost:11434/v1", "llava"},
	} {
		k, base, m, err := parseAIKey(c.in)
		expect(err == nil && k == c.key && base == c.base && m == c.model, "parseAIKey(%q) = %q %q %q %v", c.in, k, base, m, err)
	}
	sec.AnthropicAPIKey = "sk-ant-test-SECRET-abcd"
	must(t, saveSecrets(sec))
	_, b = get("/api/state")
	cl := getState()["claude"].(map[string]any)
	expect(cl["set"] == true && cl["ends"] == "abcd" && cl["model"] == MODEL && !strings.Contains(string(b), "SECRET"), "claude state %v", cl)
	c, _ = post("/api/claudekey", map[string]any{"key": ""})
	sec, _ = loadSecrets()
	expect(c == 200 && sec.AnthropicAPIKey == "", "empty key did not remove it")
}
