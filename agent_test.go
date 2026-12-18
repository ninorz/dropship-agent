package main

// Offline checks (no API keys, no Kaggle, nothing posted): go test ./...

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && commands[os.Args[1]] { // a task the web UI test started: behave like the real binary
		main()
		os.Exit(0)
	}
	if err := loadConfig(); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ffmpegInfo(path string) string {
	out, _ := exec.Command(FFMPEG, "-i", path).CombinedOutput() // exits 1 (no output file); the info is what we want
	return string(out)
}

func TestSlotsDue(t *testing.T) {
	now := time.Date(2026, 12, 4, 13, 0, 0, 0, time.Local)
	for _, c := range []struct {
		times []string
		hour  int
		want  int
	}{{[]string{"12:00", "19:00"}, 13, 1}, {[]string{"12:00", "19:00"}, 20, 2}, {[]string{"12:00"}, 9, 0}} {
		if got := slotsDue(c.times, now.Add(time.Duration(c.hour-13)*time.Hour)); got != c.want {
			t.Errorf("slotsDue(%v, %d:00) = %d, want %d", c.times, c.hour, got, c.want)
		}
	}
}

func TestWrap(t *testing.T) {
	if got := wrap("Your desk deserves this upgrade", 20); got != "Your desk deserves\nthis upgrade" {
		t.Errorf("wrap = %q", got)
	}
	if got := wrap("abcdefghijklmnopqrstuvwxy z", 20); got != "abcdefghijklmnopqrst\nuvwxy z" {
		t.Errorf("long word wrap = %q", got)
	}
}

func TestPatchSettings(t *testing.T) {
	nb := filepath.Join(t.TempDir(), "nb.ipynb")
	b, err := os.ReadFile(rootPath("kernel", "LTX-Video-Kaggle-Batch.ipynb"))
	must(t, err)
	must(t, os.WriteFile(nb, b, 0o644))
	must(t, patchSettings(nb, map[string]any{"SECONDS": 5, "SEED": 42, "MAKE_ZIP": false, "MAX_HOURS": 11.0}))
	var d struct {
		Cells []struct {
			CellType string   `json:"cell_type"`
			Source   []string `json:"source"`
		} `json:"cells"`
	}
	b, _ = os.ReadFile(nb)
	must(t, json.Unmarshal(b, &d))
	var code []string
	for _, c := range d.Cells {
		if c.CellType == "code" {
			code = append(code, strings.Join(c.Source, ""))
		}
	}
	for _, want := range []string{"SEED          = 42", "MAKE_ZIP      = False", "= 11.0"} {
		if !strings.Contains(code[0], want) {
			t.Errorf("settings cell lacks %q", want)
		}
	}
	must(t, patchSettings(nb, map[string]any{"NOT_YET_IN_NOTEBOOK": 1}))
	if b, _ = os.ReadFile(nb); !strings.Contains(string(b), "NOT_YET_IN_NOTEBOOK = 1") {
		t.Error("missing setting was not added")
	}
}

// JOBS_INLINE: photos + prompts travel inside the notebook; the Settings cell must still be valid Python
func TestJobsInline(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("python not on PATH")
	}
	tmp := t.TempDir()
	nb := filepath.Join(tmp, "nb.ipynb")
	b, err := os.ReadFile(rootPath("kernel", "LTX-Video-Kaggle-Batch.ipynb"))
	must(t, err)
	must(t, os.WriteFile(nb, b, 0o644))
	img := []byte("\xff\xd8 jpeg bytes \x00\x01")
	prompt := "a \"quoted\" lamp, it's #1\nnew line, caf\u00e9 \U0001F600 back\\slash"
	jobs := []any{map[string]any{"job": "lamp-1", "prompt": prompt, "image": "lamp.jpg", "b64": base64.StdEncoding.EncodeToString(img)}}
	for range 2 { // twice: replacing a value that holds quotes and '#' must work too
		must(t, patchSettings(nb, map[string]any{"JOBS_INLINE": jobs, "SEED": 7}))
	}
	script := `import json, sys, base64
nb = json.load(open(sys.argv[1], encoding="utf-8"))
src = next("".join(c["source"]) for c in nb["cells"] if "SETTINGS: change these" in "".join(c["source"]))
g = {}
exec(src, g)
j = g["JOBS_INLINE"][0]
open(sys.argv[2], "wb").write(base64.b64decode(j["b64"]))
open(sys.argv[3], "w", encoding="utf-8", newline="").write(j["prompt"] + "|" + j["job"] + "|" + j["image"] + "|" + str(g["SEED"]))`
	must(t, os.WriteFile(filepath.Join(tmp, "check.py"), []byte(script), 0o644))
	gotImg, gotText := filepath.Join(tmp, "img"), filepath.Join(tmp, "text")
	_, err = sh("", py, filepath.Join(tmp, "check.py"), nb, gotImg, gotText)
	must(t, err)
	if b, _ := os.ReadFile(gotImg); string(b) != string(img) {
		t.Errorf("image bytes = %q", b)
	}
	if b, _ := os.ReadFile(gotText); string(b) != prompt+"|lamp-1|lamp.jpg|7" {
		t.Errorf("python read %q", b)
	}
}

func TestPhotoAndEdit(t *testing.T) {
	tmp := t.TempDir()
	photo, padded, clip, final := filepath.Join(tmp, "photo.jpg"), filepath.Join(tmp, "padded.png"), filepath.Join(tmp, "clip.mp4"), filepath.Join(tmp, "ready", "out.mp4")
	_, err := sh("", FFMPEG, "-y", "-v", "error", "-f", "lavfi", "-i", "color=red:s=800x800", "-frames:v", "1", photo)
	must(t, err)
	must(t, padPhoto(photo, padded))
	_, err = sh("", FFMPEG, "-y", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=512x768:d=5:r=24", "-pix_fmt", "yuv420p", clip)
	must(t, err)
	must(t, edit(clip, "Your desk deserves this upgrade", final))
	fi, err := os.Stat(final)
	must(t, err)
	if info := ffmpegInfo(final); !strings.Contains(info, "1080x1920") || fi.Size() < 10_000 {
		t.Errorf("reel is not 1080x1920 or too small: %s", info)
	}
	if info := ffmpegInfo(padded); !strings.Contains(info, "512x768") {
		t.Errorf("padded photo is not 512x768: %s", info)
	}
}

func TestQuota(t *testing.T) {
	r := lastReset(time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)) // a Wednesday
	if !r.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)) || r.Weekday() != time.Saturday {
		t.Fatalf("lastReset = %v", r)
	}
	if r := lastReset(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)); !r.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("lastReset at the reset itself = %v", r)
	}
	con, err := db(":memory:")
	must(t, err)
	defer con.Close()
	q, err := quota(con)
	must(t, err)
	if q.HoursLeft != CFG.QuotaHours || q.PausedUntil != nil || q.Stage != 1 {
		t.Fatalf("fresh quota = %+v", q)
	}
	if batchSize(q) != CFG.FirstRunClips { // no speed measured yet: small smoke run
		t.Fatalf("first batch = %d", batchSize(q))
	}
	start := float64(lastReset(time.Now()).Unix())
	ins := "insert into runs(pushed_at, ended_at, status, jobs, made, rejected, stage) values(?,?,?,?,?,?,0)"
	_, err = con.Exec(ins, start+60, start+60+2.25*3600, "complete", 40, 40, 4) // 2h of clips + 15 min setup
	must(t, err)
	_, err = con.Exec(ins, start-7200, start-3600, "complete", 5, 5, 0) // last week: must not count
	must(t, err)
	q, _ = quota(con)
	if q.HoursUsed != 2.2 || q.ClipsPerHour == nil || *q.ClipsPerHour != 20 {
		t.Fatalf("quota after a run = %+v", q)
	}
	if want := min(190, CFG.MaxClipsPerRun); batchSize(q) != want { // 190 = int(20 clips/h * (11-0.4) h * 0.9)
		t.Fatalf("batch = %d, want %d", batchSize(q), want)
	}
	must(t, pauseUntilReset(con, "test"))
	if q, _ = quota(con); q.PausedUntil == nil || *q.PausedUntil != q.ResetsAt {
		t.Fatalf("pause = %+v", q)
	}
	must(t, kvDel(con, "paused_until"))
	if q, _ = quota(con); q.PausedUntil != nil {
		t.Fatal("pause not cleared")
	}

	// GPU mode: out-of-memory demotes, clean run promotes
	runAt := func(stage, jobs int) int64 {
		res, err := con.Exec("insert into runs(pushed_at, jobs, stage, status) values(?,?,?,'running')", unixNow()-3600, jobs, stage)
		must(t, err)
		id, _ := res.LastInsertId()
		return id
	}
	stage := func() int { q, _ := quota(con); return q.Stage }
	steps := []struct {
		stage, jobs, made, rej int
		st, log                string
		want                   int
	}{
		{1, 10, 3, 0, "error", "comfyui on port 8189 stopped (usually: ran out of memory)", 0},
		{0, 10, 5, 0, "complete", "", 0}, // too few clips back (5 of 10): no promotion
		{0, 10, 10, 1, "complete", "", 1},
		{1, 10, 10, 1, "complete", "", 1}, // already the top mode
	}
	for i, s := range steps {
		must(t, judgeRun(con, runAt(s.stage, s.jobs), s.st, s.made, s.rej, s.log))
		if got := stage(); got != s.want {
			t.Fatalf("step %d: stage = %d, want %d", i, got, s.want)
		}
	}
}

// any OpenAI-compatible API: images become data URLs, JSON is pulled out of a fenced reply, key sent as Bearer
func TestOpenAICompatible(t *testing.T) {
	var path, auth string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		reply, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
			"content": "```json\n{\"product_name\": \"ok\", \"clips\": []}\n```"}}}})
		w.Write(reply)
	}))
	defer srv.Close()
	var v Plan
	must(t, askOpenAICompatible(Secrets{LLMBaseURL: srv.URL + "/v1/", LLMModel: "m", LLMAPIKey: "k"},
		[]block{{MediaType: "image/png", Data: "QQ=="}, {Text: "t"}}, planSchema, &v))
	if v.ProductName != "ok" || path != "/v1/chat/completions" || auth != "Bearer k" {
		t.Fatalf("verdict %+v, path %q, auth %q", v, path, auth)
	}
	if _, ok := body["max_tokens"]; ok {
		t.Error("max_tokens was sent")
	}
	msg := body["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if u := msg["image_url"].(map[string]any)["url"]; u != "data:image/png;base64,QQ==" {
		t.Errorf("image url = %v", u)
	}
}

// overloaded provider: 5xx/429 are retried, a 400 is not
func TestOpenAICompatibleRetry(t *testing.T) {
	defer func(w func(int)) { aiWait = w }(aiWait)
	aiWait = func(int) {}
	codes := []int{503, 500, 200}
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := codes[min(n, len(codes)-1)]
		n++
		if c != 200 {
			http.Error(w, "busy", c)
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"product_name\": \"ok\", \"clips\": []}"}}]}`))
	}))
	defer srv.Close()
	var v Plan
	sec := Secrets{LLMBaseURL: srv.URL, LLMModel: "m"}
	must(t, askOpenAICompatible(sec, []block{{Text: "t"}}, planSchema, &v))
	if n != 3 || v.ProductName != "ok" {
		t.Fatalf("calls %d, verdict %+v", n, v)
	}
	codes, n = []int{400}, 0
	if err := askOpenAICompatible(sec, []block{{Text: "t"}}, planSchema, &v); err == nil || n != 1 {
		t.Fatalf("400: err %v after %d calls", err, n)
	}
}

// collect: every delivered clip waits for manual approval; no AI call, no Reel yet
func TestCollectReview(t *testing.T) {
	out := t.TempDir()
	_, err := sh("", FFMPEG, "-y", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=512x768:d=5:r=24", "-pix_fmt", "yuv420p", filepath.Join(out, "c0.mp4"))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(out, "c1.mp4"), []byte("tiny"), 0o644))
	must(t, os.WriteFile(filepath.Join(out, "prompts_used.csv"), []byte("job,file\np-0,c0.mp4\np-1,c1.mp4\n"), 0o644))
	con, err := db(":memory:")
	must(t, err)
	defer con.Close()
	for _, id := range []string{"p-0", "p-1"} {
		_, err = con.Exec("insert into jobs(id,product,prompt,hook,caption,status) values(?,'p','x','h','c','rendering')", id)
		must(t, err)
	}
	made, rejected, err := collect(con, out)
	must(t, err)
	var st0, st1, raw string
	con.QueryRow("select status, raw from jobs where id='p-0'").Scan(&st0, &raw)
	con.QueryRow("select status from jobs where id='p-1'").Scan(&st1)
	if made != 1 || rejected != 0 || st0 != "review" || raw != filepath.Join(out, "c0.mp4") || st1 != "failed" {
		t.Fatalf("made %d rejected %d, p-0 %s %s, p-1 %s", made, rejected, st0, raw, st1)
	}
}
