// dropship-agent: product photo -> AI videos (Kaggle, LTX-Video image-to-video) -> Instagram Reels on a schedule.
//
//	dropship-agent plan <product> [--n 10]   Claude looks at products/<product>/photo.* and writes N clip ideas
//	dropship-agent render                    renders every planned clip on Kaggle, edits it, QC-checks it
//	dropship-agent post [--dry-run] [--job]  posts the next ready clip for each account whose slot is due
//	dropship-agent status                    counts per product and status
//	dropship-agent resume                    clears a Kaggle quota pause
//	dropship-agent serve                     web UI on http://localhost:8765
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	_ "modernc.org/sqlite"
)

const (
	MODEL = "claude-opus-5-5"
	GRAPH = "https://graph.facebook.com/v27.0"
	W, H  = 512, 768 // notebook VERTICAL=True size; photos are padded to this so nothing gets cropped
)

var (
	ROOT      = findRoot()
	CFG       Config
	FFMPEG    = findFFmpeg()
	home, _   = os.UserHomeDir()
	HOOKSJSON = filepath.Join(home, ".claude/plugins/cache/instagram-agent-skill/instagram-agent/1.0.0/skills/ig-reel/hooks.json")
)

// rootPath joins elem onto the project root.
func rootPath(elem ...string) string { return filepath.Join(append([]string{ROOT}, elem...)...) }

// findRoot: the folder holding the built binary (Task Scheduler runs it from anywhere), else the current folder (go run).
func findRoot() string {
	if exe, err := os.Executable(); err == nil {
		if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "config.json")); err == nil {
			return filepath.Dir(exe)
		}
	}
	d, _ := os.Getwd()
	return d
}

func findFFmpeg() string {
	if p := os.Getenv("FFMPEG"); p != "" {
		return p
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	// shortcut: reuses the ffmpeg the old Python setup downloaded (imageio-ffmpeg); put ffmpeg on PATH to drop this
	m, _ := filepath.Glob(filepath.Join(os.Getenv("APPDATA"), "Python", "*", "site-packages", "imageio_ffmpeg", "binaries", "ffmpeg*.exe"))
	if len(m) > 0 {
		return m[len(m)-1]
	}
	return "ffmpeg"
}

type Config struct {
	KaggleUsername    string  `json:"kaggle_username"`
	Seconds           int     `json:"seconds"`
	QuotaHours        float64 `json:"quota_hours"`
	QuotaResetDay     string  `json:"quota_reset_day"`
	QuotaResetHourUTC int     `json:"quota_reset_hour_utc"`
	GPUAuto           bool    `json:"gpu_auto"`
	FirstRunClips     int     `json:"first_run_clips"`
	MaxClipsPerRun    int     `json:"max_clips_per_run"`
}

func loadConfig() error {
	c := Config{Seconds: 5, QuotaHours: 30, QuotaResetDay: "sat", GPUAuto: true, FirstRunClips: 5, MaxClipsPerRun: 150}
	b, err := os.ReadFile(rootPath("config.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return fmt.Errorf("config.json: %w", err)
	}
	CFG = c
	return nil
}

// ---------------- state ----------------

func db(path string) (*sql.DB, error) {
	if path == "" {
		path = rootPath("state.db") // tests pass ":memory:"
	}
	con, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	con.SetMaxOpenConns(1) // one connection: ":memory:" stays one database, and sqlite writes never race
	for _, q := range []string{
		`create table if not exists jobs(
			id text primary key, product text, prompt text, hook text, caption text,
			status text,          -- planned | rendering | review | ready | rejected | failed | posted | discarded
			video text, note text, media_id text, posted_at text)`,
		`create table if not exists runs(
			id integer primary key, pushed_at real, ended_at real, status text,
			jobs integer, made integer, rejected integer, stage integer, note text)`,
		`create table if not exists kv(k text primary key, v text)`,
	} {
		if _, err := con.Exec(q); err != nil {
			con.Close()
			return nil, err
		}
	}
	if !exists(con, "select 1 from pragma_table_info('jobs') where name='raw'") {
		// raw Kaggle clip, so a hook can be re-edited later
		if _, err := con.Exec("alter table jobs add column raw text"); err != nil {
			con.Close()
			return nil, err
		}
	}
	return con, nil
}

// rowsOf returns rows as column->value maps (nil for NULL), the shape the web UI receives.
func rowsOf(con *sql.DB, q string, args ...any) ([]map[string]any, error) {
	rs, err := con.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	cols, _ := rs.Columns()
	out := []map[string]any{}
	for rs.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rs.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				vals[i] = string(b)
			}
			m[c] = vals[i]
		}
		out = append(out, m)
	}
	return out, rs.Err()
}

func rowOf(con *sql.DB, q string, args ...any) (map[string]any, error) {
	rs, err := rowsOf(con, q, args...)
	if err != nil || len(rs) == 0 {
		return nil, err
	}
	return rs[0], nil
}

func exists(con *sql.DB, q string, args ...any) bool {
	r, _ := rowOf(con, q, args...)
	return r != nil
}

func str(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func num(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

func kvGet(con *sql.DB, k string) (string, bool) {
	var v string
	if con.QueryRow("select v from kv where k=?", k).Scan(&v) != nil {
		return "", false
	}
	return v, true
}

func kvSet(con *sql.DB, k, v string) error {
	_, err := con.Exec("insert into kv(k,v) values(?,?) on conflict(k) do update set v=excluded.v", k, v)
	return err
}

func kvDel(con *sql.DB, k string) error {
	_, err := con.Exec("delete from kv where k=?", k)
	return err
}

// ---------------- Kaggle quota + GPU mode ----------------

// GPU modes, tried in order (agent guide 11.4): promoted after a good run, demoted on out-of-memory / bad clips
var STAGES = []struct {
	Name       string
	Both, FP16 bool
}{{"1 GPU", false, true}, {"2 GPUs", true, true}} // fp16 always: LTX in fp32 on a T4 is ~2.5x slower (measured)

var quotaWords = []string{"quota", "no gpu found", "exceeded your"}

func hasAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func unixNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func r1(x float64) float64 { return math.RoundToEven(x*10) / 10 }

func fmtTS(ts float64) string { return time.Unix(int64(ts), 0).Format("Mon 02 Jan 15:04") }

// lastReset: most recent weekly quota reset (UTC). shortcut: the weekday/hour are config values; check them against
// the countdown on kaggle.com → Settings → Quotas and fix config.json if Kaggle differs.
func lastReset(now time.Time) time.Time {
	now = now.UTC()
	day := strings.Index("montuewedthufrisatsun", CFG.QuotaResetDay) / 3
	wd := (int(now.Weekday()) + 6) % 7 // Monday = 0
	d := now.AddDate(0, 0, -((wd-day)%7+7)%7)
	r := time.Date(d.Year(), d.Month(), d.Day(), CFG.QuotaResetHourUTC, 0, 0, 0, time.UTC)
	if r.After(now) {
		r = r.AddDate(0, 0, -7)
	}
	return r
}

type Quota struct {
	HoursUsed    float64  `json:"hours_used"`
	HoursLeft    float64  `json:"hours_left"`
	ResetsAt     float64  `json:"resets_at"`
	ClipsPerHour *int     `json:"clips_per_hour"`
	PausedUntil  *float64 `json:"paused_until"`
	PauseReason  *string  `json:"pause_reason"`
	Stage        int      `json:"stage"`
	Mode         string   `json:"mode"`
}

// quota: GPU hours used/left this week (counted from our own runs' wall-clock time), clips/hour, pause, GPU mode.
func quota(con *sql.DB) (Quota, error) {
	now, reset := unixNow(), lastReset(time.Now())
	start := float64(reset.Unix())
	runs, err := rowsOf(con, "select * from runs where coalesce(ended_at, ?) > ?", now, start)
	if err != nil {
		return Quota{}, err
	}
	used := 0.0
	for _, r := range runs {
		end := now
		if r["ended_at"] != nil {
			end = num(r["ended_at"])
		}
		used += end - math.Max(num(r["pushed_at"]), start)
	}
	used /= 3600
	q := Quota{HoursUsed: r1(used), HoursLeft: r1(math.Max(0, CFG.QuotaHours-used)), ResetsAt: float64(reset.AddDate(0, 0, 7).Unix())}
	if g, _ := rowOf(con, "select * from runs where status='complete' and made > 0 order by ended_at desc limit 1"); g != nil {
		cph := int(math.RoundToEven(num(g["made"]) / math.Max(0.1, (num(g["ended_at"])-num(g["pushed_at"]))/3600-0.25))) // ~15 min setup
		q.ClipsPerHour = &cph
	}
	if v, ok := kvGet(con, "paused_until"); ok {
		if p, _ := strconv.ParseFloat(v, 64); p > now {
			q.PausedUntil = &p
		}
	}
	if v, ok := kvGet(con, "pause_reason"); ok {
		q.PauseReason = &v
	}
	if CFG.GPUAuto {
		q.Stage = 1 // 2 GPUs: measured safe on Kaggle's T4 x2
		if v, ok := kvGet(con, "gpu_stage"); ok {
			q.Stage, _ = strconv.Atoi(v)
		}
		q.Stage = max(0, min(q.Stage, len(STAGES)-1))
	}
	q.Mode = STAGES[q.Stage].Name
	return q, nil
}

func pauseUntilReset(con *sql.DB, reason string) error {
	q, err := quota(con)
	if err != nil {
		return err
	}
	if err := kvSet(con, "paused_until", strconv.FormatFloat(q.ResetsAt, 'f', -1, 64)); err != nil {
		return err
	}
	if err := kvSet(con, "pause_reason", reason); err != nil {
		return err
	}
	fmt.Printf("Rendering paused until the weekly Kaggle reset (%s): %s\n", fmtTS(q.ResetsAt), reason)
	return nil
}

func batchSize(q Quota) int {
	if q.ClipsPerHour == nil || *q.ClipsPerHour == 0 {
		return CFG.FirstRunClips // first run = smoke test (agent guide: 3-5 prompts), also measures speed
	}
	hours := math.Min(q.HoursLeft, 11.0) - 0.4 // leave room for setup and the end-of-run download
	return max(1, min(int(float64(*q.ClipsPerHour)*hours*0.9), CFG.MaxClipsPerRun))
}

// judgeRun records the run, then moves the GPU mode up after a clean run or down after trouble.
func judgeRun(con *sql.DB, runID int64, st string, made, rejected int, log string) error {
	run, err := rowOf(con, "select * from runs where id=?", runID)
	if err != nil || run == nil {
		return fmt.Errorf("run %d not found: %v", runID, err)
	}
	stage, jobs, note := int(num(run["stage"])), num(run["jobs"]), ""
	oom := strings.Contains(log, "ran out of memory") || strings.Contains(log, "stopped (usually")
	switch {
	case oom && stage > 0:
		stage, note = stage-1, "out of memory: back to "+STAGES[stage-1].Name
	case st == "complete" && jobs > 0 && float64(made) >= 0.8*jobs && stage < len(STAGES)-1 && CFG.GPUAuto:
		stage, note = stage+1, "clean run: next run tries "+STAGES[stage+1].Name
	}
	if _, err := con.Exec("update runs set ended_at=?, status=?, made=?, rejected=?, note=? where id=?",
		unixNow(), st, made, rejected, note, runID); err != nil {
		return err
	}
	if note != "" {
		fmt.Println(note)
	}
	return kvSet(con, "gpu_stage", strconv.Itoa(stage))
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func head(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func sh(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %v\n%s\n%s", name, strings.Join(args, " "), err, tail(out.String(), 2000), tail(errb.String(), 2000))
	}
	return out.String(), nil
}

// kaggle runs the official CLI; a 429 is retried twice with backoff, 401/403/429 errors get a one-line fix.
func kaggle(args ...string) (string, error) {
	for try := 0; ; try++ {
		out, err := sh("", "kaggle", args...)
		if err == nil || try == 2 || !kaggleBusy(err) {
			return out, kaggleHint(err)
		}
		kaggleWait(try)
	}
}

func photoOf(product string) (string, error) {
	found, _ := filepath.Glob(rootPath("products", product, "photo.*"))
	if len(found) == 0 {
		return "", fmt.Errorf("put the product photo at products/%s/photo.jpg (or .png)", product)
	}
	return found[0], nil
}

// block is one piece of a prompt: an image (Data set) or text.
type block struct{ MediaType, Data, Text string }

func imageBlock(path string) (block, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return block{}, err
	}
	mt := "image/jpeg"
	if strings.HasSuffix(strings.ToLower(path), ".png") {
		mt = "image/png"
	}
	return block{MediaType: mt, Data: base64.StdEncoding.EncodeToString(b)}, nil
}

// ask sends content to the configured AI and decodes its JSON reply (matching schema) into out.
func ask(content []block, schema map[string]any, out any, maxTokens int64) error {
	sec, err := loadSecrets()
	if err != nil {
		return err
	}
	if sec.LLMBaseURL != "" {
		return askOpenAICompatible(sec, content, schema, out)
	}
	// key saved in the web UI wins; otherwise the SDK's usual lookup (ANTHROPIC_API_KEY, `ant auth login`)
	var opts []option.RequestOption
	if sec.AnthropicAPIKey != "" {
		opts = append(opts, option.WithAPIKey(sec.AnthropicAPIKey))
	}
	model := MODEL
	if sec.AnthropicModel != "" {
		model = sec.AnthropicModel
	}
	var blocks []anthropic.ContentBlockParamUnion
	for _, b := range content {
		if b.Data != "" {
			blocks = append(blocks, anthropic.NewImageBlockBase64(b.MediaType, b.Data))
		} else {
			blocks = append(blocks, anthropic.NewTextBlock(b.Text))
		}
	}
	client := anthropic.NewClient(opts...)
	resp, err := client.Messages.New(context.Background(), anthropic.MessageNewParams{
		Model:     model,
		MaxTokens: maxTokens,
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortMedium,
			Format: anthropic.JSONOutputFormatParam{Schema: schema},
		},
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(blocks...)},
	})
	if err != nil {
		return err
	}
	if resp.StopReason == anthropic.StopReasonRefusal {
		return fmt.Errorf("Claude declined: %+v", resp.StopDetails)
	}
	for _, c := range resp.Content {
		if t, ok := c.AsAny().(anthropic.TextBlock); ok {
			return json.Unmarshal([]byte(t.Text), out)
		}
	}
	return errors.New("Claude returned no text")
}

// askOpenAICompatible: any OpenAI-compatible chat API (OpenAI, Gemini, OpenRouter, Groq, Ollama...). The model must accept images.
var aiWait = func(try int) { time.Sleep(backoff(try, 5*time.Second)) } // ~5, 10, 20, 40 s; tests stub it

func askOpenAICompatible(sec Secrets, content []block, schema map[string]any, out any) error {
	parts := []any{}
	for _, b := range content {
		if b.Data != "" {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + b.MediaType + ";base64," + b.Data}})
		} else {
			parts = append(parts, map[string]any{"type": "text", "text": b.Text})
		}
	}
	// shortcut: schema asked for in the prompt, not response_format, since providers support that unevenly
	sj, _ := json.Marshal(schema)
	parts = append(parts, map[string]any{"type": "text", "text": "Reply with only a JSON object (no markdown) matching this JSON schema:\n" + string(sj)})
	// no max_tokens: Groq caps it per model and OpenAI reasoning models refuse the name
	body, _ := json.Marshal(map[string]any{"model": sec.LLMModel, "messages": []any{map[string]any{"role": "user", "content": parts}}})
	var raw []byte
	for try := 0; ; try++ { // overloaded providers (429/5xx, dropped connections) usually answer on a retry
		req, _ := http.NewRequest("POST", strings.TrimRight(sec.LLMBaseURL, "/")+"/chat/completions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if sec.LLMAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+sec.LLMAPIKey)
		}
		r, err := (&http.Client{Timeout: 600 * time.Second}).Do(req)
		code := 0
		if err == nil {
			raw, _ = io.ReadAll(r.Body)
			r.Body.Close()
			code = r.StatusCode
			if code < 400 {
				break
			}
			err = fmt.Errorf("AI API error %d: %s", code, head(string(raw), 500))
		}
		if try >= 4 || (code != 0 && code != 429 && code < 500) {
			return err
		}
		aiWait(try)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) == 0 {
		return fmt.Errorf("AI API gave an unexpected reply: %s", head(string(raw), 500))
	}
	text := resp.Choices[0].Message.Content
	i, j := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if i < 0 || j < i {
		return fmt.Errorf("AI reply had no JSON object: %s", head(text, 300))
	}
	return json.Unmarshal([]byte(text[i:j+1]), out)
}

// ---------------- 1. plan ----------------

type Clip struct {
	Prompt  string `json:"prompt"`
	Hook    string `json:"hook"`
	Caption string `json:"caption"`
}

type Plan struct {
	ProductName string `json:"product_name"`
	Clips       []Clip `json:"clips"`
}

// obj is a strict JSON-schema object: every property required, nothing extra (structured outputs need both).
func obj(props map[string]any) map[string]any {
	req := []string{}
	for k := range props {
		req = append(req, k)
	}
	sort.Strings(req)
	return map[string]any{"type": "object", "additionalProperties": false, "required": req, "properties": props}
}

var (
	strT       = map[string]any{"type": "string"}
	planSchema = obj(map[string]any{"product_name": strT, "clips": map[string]any{"type": "array", "items": obj(map[string]any{"prompt": strT, "hook": strT, "caption": strT})}})
)

func hookFormulas() string {
	b, err := os.ReadFile(HOOKSJSON)
	if err != nil {
		return ""
	}
	var d struct {
		Hooks []struct {
			Name     string `json:"name"`
			OnScreen string `json:"on_screen"`
			Trap     string `json:"trap"`
		} `json:"hooks"`
	}
	json.Unmarshal(b, &d)
	var lines []string
	for _, h := range d.Hooks {
		lines = append(lines, fmt.Sprintf("- %s: e.g. on screen %q. Trap: %s", h.Name, h.OnScreen, h.Trap))
	}
	return strings.Join(lines, "\n")
}

func plan(product string, n int) error {
	notes := "(none)"
	if b, err := os.ReadFile(rootPath("products", product, "notes.txt")); err == nil {
		notes = string(b)
	}
	text := fmt.Sprintf(`You plan short vertical Instagram Reels that sell one dropshipping product. The photo above is the product.
Seller notes (price, audience, selling points): %s

Write %d different clips. Each clip is a 5-second AI video that STARTS from this exact photo (image-to-video, LTX-Video).

prompt: one paragraph, 50-90 words, for the video model. Describe the product exactly as it looks in the photo
(colour, shape, material) so it stays the same, then ONE continuous shot with gentle, realistic motion: slow
push-in, slow orbit, light sweeping across it, soft shadows moving, steam/water/particles around it if they fit.
No people, no hands, no new text or logos, no cuts, no fast motion. Vary camera move, light and mood across clips.

hook: on-screen text for the first second, 6 words or fewer, plain text, no emoji, no hashtags, aimed at the buyer.
Use a different formula per clip where it fits:
%s

caption: 1-3 short lines that sell (benefit, not features), a call to action ("link in bio"), then 5-8 relevant
hashtags. No emoji spam, no em dashes, no claims the seller notes do not support.`, notes, n, hookFormulas())
	photo, err := photoOf(product)
	if err != nil {
		return err
	}
	img, err := imageBlock(photo)
	if err != nil {
		return err
	}
	var p Plan
	if err := ask([]block{img, {Text: text}}, planSchema, &p, 16000); err != nil {
		return err
	}
	con, err := db("")
	if err != nil {
		return err
	}
	defer con.Close()
	run := time.Now().Format("20060102150405")
	for k, c := range p.Clips {
		if _, err := con.Exec("insert into jobs(id,product,prompt,hook,caption,status) values(?,?,?,?,?,'planned')",
			fmt.Sprintf("%s-%s-%03d", product, run, k+1), product, strings.Join(strings.Fields(c.Prompt), " "),
			strings.TrimSpace(c.Hook), strings.TrimSpace(c.Caption)); err != nil {
			return err
		}
	}
	fmt.Printf("%s: %d clips planned\n", p.ProductName, len(p.Clips))
	return nil
}

// ---------------- 2. render on Kaggle ----------------

// pyRepr writes a value the way Python's repr() does, since the Settings cell is Python code.
func pyRepr(v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		s := strconv.FormatFloat(x, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	case string: // '#' escaped so patchSettings' comment-aware regex never splits a value
		return strings.ReplaceAll(strconv.Quote(x), "#", `\x23`)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = pyRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyRepr(k) + ": " + pyRepr(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

func joinSource(src any) string {
	switch s := src.(type) {
	case string:
		return s
	case []any:
		var b strings.Builder
		for _, l := range s {
			b.WriteString(str(l))
		}
		return b.String()
	}
	return ""
}

// patchSettings sets variables in the notebook's Settings cell (from the agent guide, section 5).
func patchSettings(nbPath string, values map[string]any) error {
	raw, err := os.ReadFile(nbPath)
	if err != nil {
		return err
	}
	var nb map[string]any
	if err := json.Unmarshal(raw, &nb); err != nil {
		return err
	}
	cells, _ := nb["cells"].([]any)
	var cell map[string]any
	for _, c := range cells {
		m, _ := c.(map[string]any)
		if m["cell_type"] == "code" && strings.Contains(joinSource(m["source"]), "SETTINGS: change these") {
			cell = m
			break
		}
	}
	if cell == nil {
		return errors.New("no Settings cell in the notebook")
	}
	src := joinSource(cell["source"])
	for name, value := range values {
		re := regexp.MustCompile(`(?m)^(` + regexp.QuoteMeta(name) + `\s*=\s*)([^\n#]*?)(\s*(#.*)?)$`)
		m := re.FindStringSubmatchIndex(src)
		if m == nil { // not in this notebook version yet: add it at the end of the cell
			src = strings.TrimRight(src, "\n") + "\n" + name + " = " + pyRepr(value)
			continue
		}
		src = src[:m[4]] + pyRepr(value) + src[m[5]:]
	}
	lines := strings.Split(src, "\n")
	out := make([]any, len(lines))
	for i, l := range lines {
		if i < len(lines)-1 {
			l += "\n"
		}
		out[i] = l
	}
	cell["source"] = out
	return writeJSON(nbPath, nb, " ")
}

func writeJSON(path string, v any, indent string) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return os.WriteFile(path, bytes.TrimRight(b.Bytes(), "\n"), 0o644)
}

func padPhoto(src, dst string) error {
	// white padding to the clip's 2:3 frame, so the model never sees a cropped product
	_, err := sh("", FFMPEG, "-y", "-v", "error", "-i", src, "-vf",
		fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=white", W, H, W, H), "-q:v", "2", dst)
	return err
}

func kernelStatus(kernel string) (string, error) {
	out, err := kaggle("kernels", "status", kernel)
	if err != nil {
		return "", err
	}
	out = strings.ToLower(out)
	for _, s := range []string{"complete", "error", "cancel", "running", "queued"} {
		if strings.Contains(out, s) {
			return s, nil
		}
	}
	return strings.TrimSpace(out), nil
}

func render() error {
	unlock, ok := renderLock()
	if !ok {
		fmt.Println("another render is already running; nothing to do")
		return nil
	}
	defer unlock()
	user := CFG.KaggleUsername
	if user == "" {
		return errors.New("set your Kaggle username in the web UI sidebar (config.json kaggle_username)")
	}
	kernel, dataset := user+"/ltx-video-kaggle-batch", user+"/dropship-agent-jobs"
	con, err := db("")
	if err != nil {
		return err
	}
	defer con.Close()
	const rendering = "select 1 from jobs where status='rendering'"
	pushed := !exists(con, rendering)
	if pushed {
		q, err := quota(con)
		if err != nil {
			return err
		}
		if q.PausedUntil != nil {
			fmt.Printf("Kaggle quota paused until %s (%s). Use 'Resume now' in the app if the quota is back sooner.\n",
				fmtTS(*q.PausedUntil), str(deref(q.PauseReason)))
			return nil
		}
		kvDel(con, "paused_until")
		if q.HoursLeft < 1 {
			return pauseUntilReset(con, fmt.Sprintf("only %v GPU hours left this week", q.HoursLeft))
		}
		if err := push(con, kernel, dataset, q); err != nil { // else: resume waiting on the run an interrupted call pushed
			if hasAny(strings.ToLower(err.Error()), quotaWords) {
				return pauseUntilReset(con, "Kaggle refused the run (GPU quota)")
			}
			return err
		}
	}
	if !exists(con, rendering) {
		return nil
	}
	var runID int64
	if r, _ := rowOf(con, "select id from runs where ended_at is null order by id desc limit 1"); r != nil {
		runID = int64(num(r["id"]))
	} else { // run pushed before run tracking existed
		var n int
		con.QueryRow("select count(*) from jobs where status='rendering'").Scan(&n)
		res, err := con.Exec("insert into runs(pushed_at, jobs, stage, status) values(?,?,0,'running')", unixNow(), n)
		if err != nil {
			return err
		}
		runID, _ = res.LastInsertId()
	}

	// poll often (a status call takes ~1 s); right after a push, a finished status can still be the previous
	// version's, so it only counts once the new run was seen queued/running or after 2 minutes
	t0, live, fails, last, shown := time.Now(), !pushed, 0, "", time.Now()
	var st string
	for {
		st, err = kernelStatus(kernel)
		if err != nil {
			if fails++; fails >= 5 {
				return err
			}
		} else {
			fails, live = 0, live || st == "running" || st == "queued"
			if (st == "complete" || st == "error" || st == "cancel") && (live || time.Since(t0) > 2*time.Minute) {
				break
			}
			if st != last || time.Since(shown) > 5*time.Minute {
				fmt.Printf("[%.1f min] kaggle: %s\n", time.Since(t0).Minutes(), st)
				last, shown = st, time.Now()
			}
		}
		if time.Since(t0) > 12*time.Hour+30*time.Minute {
			return errors.New("Kaggle run did not finish in time; run  dropship-agent render  again later")
		}
		wait := 15 * time.Second
		if time.Since(t0) > 30*time.Minute { // long batch: fewer CLI calls
			wait = time.Minute
		}
		time.Sleep(wait)
	}
	fmt.Printf("[%.1f min] kaggle: %s\n", time.Since(t0).Minutes(), st)

	out := rootPath("out", time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if _, err := kaggle("kernels", "output", kernel, "-p", out); err != nil { // downloads even after an error: partial videos + log
		return err
	}
	var logs strings.Builder
	filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".log") {
			b, _ := os.ReadFile(p)
			logs.WriteString(string(b) + " ")
		}
		return nil
	})
	log := strings.ToLower(logs.String())
	made, rejected, err := collect(con, out)
	if err != nil {
		return err
	}
	if err := judgeRun(con, runID, st, made, rejected, log); err != nil {
		return err
	}
	if st != "complete" {
		fmt.Printf("Kaggle ended with '%s'. Clips it did not make go back to 'planned'. Log: %s\n", st, out)
		if hasAny(log, quotaWords) {
			pauseUntilReset(con, "Kaggle stopped the run (GPU quota used up, or GPU not available)")
		}
	}
	_, err = con.Exec("update jobs set status='planned' where status='rendering'") // retry only what is missing
	return err
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func push(con *sql.DB, kernel, dataset string, q Quota) error {
	todo, err := rowsOf(con, "select * from jobs where status='planned' order by id limit ?", batchSize(q))
	if err != nil {
		return err
	}
	if len(todo) == 0 {
		fmt.Println("nothing planned: run  dropship-agent plan <product>  first")
		return nil
	}
	speed := " | first run measures speed"
	if q.ClipsPerHour != nil && *q.ClipsPerHour > 0 {
		speed = fmt.Sprintf(" | ~%d clips/hour", *q.ClipsPerHour)
	}
	fmt.Printf("%d clips this run | %v GPU h left this week | mode: %s%s\n", len(todo), q.HoursLeft, q.Mode, speed)
	if st, err := kernelStatus(kernel); err == nil && (st == "running" || st == "queued") {
		return errors.New("a Kaggle run started elsewhere is still in progress; try again later")
	}

	// padded photos (JPEG); jobs go inline in the notebook (JOBS_INLINE), which skips the dataset upload and its
	// minutes-long "ready" wait. Only a batch too big for one notebook still goes through the dataset.
	ds := rootPath("dataset")
	os.MkdirAll(ds, 0o755)
	old, _ := filepath.Glob(filepath.Join(ds, "*"))
	for _, f := range old {
		if filepath.Base(f) != "dataset-metadata.json" {
			os.Remove(f)
		}
	}
	b64 := map[string]string{}
	for _, r := range todo {
		p := str(r["product"])
		if _, ok := b64[p]; ok {
			continue
		}
		photo, err := photoOf(p)
		if err != nil {
			return err
		}
		if err := padPhoto(photo, filepath.Join(ds, p+".jpg")); err != nil {
			return err
		}
		b, err := os.ReadFile(filepath.Join(ds, p+".jpg"))
		if err != nil {
			return err
		}
		b64[p] = base64.StdEncoding.EncodeToString(b)
	}
	inline, size := []any{}, 0
	for _, r := range todo {
		p := str(r["product"])
		inline = append(inline, map[string]any{"job": str(r["id"]), "prompt": str(r["prompt"]), "image": p + ".jpg", "b64": b64[p]})
		size += len(b64[p]) + len(str(r["prompt"]))
	}
	sources := []string{}
	if size > 20<<20 { // keep the notebook push small: big batches use the dataset path
		inline, sources = []any{}, []string{dataset}
		if err := writeJSON(filepath.Join(ds, "dataset-metadata.json"), map[string]any{
			"title": "dropship-agent-jobs", "id": dataset, "licenses": []any{map[string]any{"name": "CC0-1.0"}}}, " "); err != nil {
			return err
		}
		f, err := os.Create(filepath.Join(ds, "jobs.csv"))
		if err != nil {
			return err
		}
		w := csv.NewWriter(f)
		w.Write([]string{"job", "image", "prompt"})
		for _, r := range todo {
			w.Write([]string{str(r["id"]), str(r["product"]) + ".jpg", str(r["prompt"])})
		}
		w.Flush()
		f.Close()
		if err := w.Error(); err != nil {
			return err
		}
		if _, err := kaggle("datasets", "version", "-p", ds, "-m", fmt.Sprintf("%d jobs", len(todo))); err != nil {
			if _, err := kaggle("datasets", "create", "-p", ds); err != nil { // first run: dataset does not exist yet (stays private)
				return err
			}
		}
		ready := false
		for range 120 {
			out, err := kaggle("datasets", "status", dataset)
			if err == nil && strings.Contains(strings.ToLower(out), "ready") {
				ready = true
				break
			}
			time.Sleep(5 * time.Second)
		}
		if !ready {
			return errors.New("Kaggle dataset never became ready")
		}
	}

	// kernel: patched settings + metadata, then push
	kd := rootPath("kernel")
	nb := filepath.Join(kd, "LTX-Video-Kaggle-Batch.ipynb")
	s := STAGES[q.Stage]
	if err := patchSettings(nb, map[string]any{
		"SECONDS": CFG.Seconds, "VERTICAL": true, "SEED": rand.IntN(1_000_000) + 1,
		"USE_BOTH_GPUS": s.Both && len(todo) > 1,                            // one clip: one GPU is ~10 s faster "FAST_FP16": s.FP16, "MAKE_ZIP": false,
		"MAX_HOURS":     r1(math.Max(0.5, math.Min(11.0, q.HoursLeft-0.3))), // stop before the quota runs out
		"JOBS_INLINE":   inline,
	}); err != nil {
		return err
	}
	defer patchSettings(nb, map[string]any{"JOBS_INLINE": []any{}}) // keep the photos out of the notebook on disk
	if err := writeJSON(filepath.Join(kd, "kernel-metadata.json"), map[string]any{
		"id": kernel, "title": "LTX Video Kaggle Batch", "code_file": filepath.Base(nb), "language": "python",
		"kernel_type": "notebook", "is_private": true, "enable_gpu": true, "enable_internet": true,
		"dataset_sources": sources, "competition_sources": []string{}, "kernel_sources": []string{}}, " "); err != nil {
		return err
	}
	if _, err := kaggle("kernels", "push", "-p", kd); err != nil {
		return err
	}
	for _, r := range todo {
		if _, err := con.Exec("update jobs set status='rendering' where id=?", r["id"]); err != nil {
			return err
		}
	}
	if _, err := con.Exec("insert into runs(pushed_at, jobs, stage, status) values(?,?,?,'running')", unixNow(), len(todo), q.Stage); err != nil {
		return err
	}
	return nil
}

// findFile returns the first file under root whose path ends with name (name may hold folders).
func findFile(root, name string) string {
	name = "/" + strings.TrimPrefix(filepath.ToSlash(name), "./")
	found := ""
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if found == "" && err == nil && !d.IsDir() && strings.HasSuffix(filepath.ToSlash(p), name) {
			found = p
		}
		return nil
	})
	return found
}

// collect queues the clips Kaggle delivered for your approval in the web UI (rejected is always 0 now).
func collect(con *sql.DB, out string) (made, rejected int, err error) {
	manifest := findFile(out, "prompts_used.csv")
	if manifest == "" {
		return 0, 0, nil
	}
	f, err := os.Open(manifest)
	if err != nil {
		return 0, 0, err
	}
	recs, err := csv.NewReader(f).ReadAll()
	f.Close()
	if err != nil || len(recs) == 0 {
		return 0, 0, err
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[h] = i
	}
	get := func(rec []string, k string) string {
		if i, ok := col[k]; ok && i < len(rec) {
			return rec[i]
		}
		return ""
	}
	for _, rec := range recs[1:] {
		job, err := rowOf(con, "select * from jobs where id=? and status='rendering'", get(rec, "job"))
		if err != nil {
			return made, 0, err
		}
		clip := ""
		if file := get(rec, "file"); file != "" {
			clip = findFile(out, file)
		}
		if job == nil || clip == "" {
			continue
		}
		id := str(job["id"])
		if fi, err := os.Stat(clip); err != nil || fi.Size() < 10_000 {
			con.Exec("update jobs set status='failed', note='empty clip' where id=?", id)
			continue
		}
		if _, err := con.Exec("update jobs set status='review', raw=?, note='waiting for your approval' where id=?", clip, id); err != nil {
			return made, 0, err
		}
		made++
	}
	return made, 0, nil
}

// ---------------- 3. QC + edit ----------------

// wrap breaks text into lines of at most width characters, like Python's textwrap.fill.
func wrap(text string, width int) string {
	var lines []string
	line := ""
	for _, w := range strings.Fields(text) {
		for len([]rune(w)) > width { // a word longer than a line is split
			r := []rune(w)
			if line != "" {
				lines, line = append(lines, line), ""
			}
			lines, w = append(lines, string(r[:width])), string(r[width:])
		}
		switch {
		case w == "":
		case line == "":
			line = w
		case len([]rune(line))+1+len([]rune(w)) <= width:
			line += " " + w
		default:
			lines, line = append(lines, line), w
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// edit: 512x768 -> 1080x1920 Reel: video in the lower part, hook text in a black band on top, optional music.
func edit(clip, hook, final string) error {
	clip, _ = filepath.Abs(clip)
	dir := filepath.Dir(final)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// one hook file per clip: collect runs edits in parallel
	hookFile := strings.TrimSuffix(filepath.Base(final), ".mp4") + ".hook.txt"
	if err := os.WriteFile(filepath.Join(dir, hookFile), []byte(wrap(hook, 20)), 0o644); err != nil { // \n only: \r\n would draw blank lines
		return err
	}
	defer os.Remove(filepath.Join(dir, hookFile))
	vf := "scale=1080:1620:flags=lanczos,pad=1080:1920:0:300:color=black," +
		"drawtext=fontfile='C\\:/Windows/Fonts/arialbd.ttf':textfile=" + hookFile + ":fontcolor=white:fontsize=64:" +
		"line_spacing=10:x=(w-text_w)/2:y=(300-text_h)/2"
	args := []string{"-y", "-v", "error", "-i", clip}
	if music, _ := filepath.Glob(rootPath("music", "*.mp3")); len(music) > 0 {
		args = append(args, "-i", music[rand.IntN(len(music))], "-map", "0:v", "-map", "1:a", "-c:a", "aac", "-shortest")
	} else {
		args = append(args, "-an")
	}
	args = append(args, "-vf", vf, "-r", "30", "-c:v", "libx264", "-crf", "20", "-pix_fmt", "yuv420p", "-movflags", "+faststart", filepath.Base(final))
	_, err := sh(dir, FFMPEG, args...)
	return err
}

// ---------------- 4. post ----------------

func slotsDue(times []string, now time.Time) int {
	n := 0
	for _, t := range times {
		if p, err := time.Parse("15:04", t); err == nil &&
			!time.Date(now.Year(), now.Month(), now.Day(), p.Hour(), p.Minute(), 0, 0, now.Location()).After(now) {
			n++
		}
	}
	return n
}

func igOnce(method, endpoint, token string, query, form url.Values) (map[string]any, error) {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("access_token", token)
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, endpoint+"?"+q.Encode(), body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	r, err := (&http.Client{Timeout: 120 * time.Second}).Do(req)
	if err != nil {
		return nil, redact(err)
	}
	defer r.Body.Close()
	noteUsage(r.Header)
	raw, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 {
		return nil, graphErr(r.StatusCode, raw)
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

// publish: Reel via the official Graph API, resumable upload (no public hosting needed).
func publish(acc *AccountCfg, token, video, caption string) (string, error) {
	c, err := ig("POST", GRAPH+"/"+acc.IGUserID+"/media", token, nil,
		url.Values{"media_type": {"REELS"}, "upload_type": {"resumable"}, "caption": {caption}})
	if err != nil {
		return "", err
	}
	id := str(c["id"])
	f, err := os.Open(video)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, _ := f.Stat()
	upload := str(c["uri"])
	if upload == "" {
		upload = "https://rupload.facebook.com/ig-api-upload/v27.0/" + id
	}
	req, _ := http.NewRequest("POST", upload, f)
	req.ContentLength = fi.Size()
	req.Header.Set("Authorization", "OAuth "+token)
	req.Header.Set("offset", "0")
	req.Header.Set("file_size", strconv.FormatInt(fi.Size(), 10))
	r, err := (&http.Client{Timeout: 600 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	raw, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 {
		return "", fmt.Errorf("upload %d: %s", r.StatusCode, head(string(raw), 800))
	}
	for range 20 { // Meta suggests polling about once a minute; videos usually finish in 1-3 min
		time.Sleep(30 * time.Second)
		st, err := ig("GET", GRAPH+"/"+id, token, url.Values{"fields": {"status_code,status"}}, nil)
		if err != nil {
			return "", err
		}
		switch str(st["status_code"]) {
		case "FINISHED":
			m, err := ig("POST", GRAPH+"/"+acc.IGUserID+"/media_publish", token, nil, url.Values{"creation_id": {id}})
			if err != nil {
				return "", err
			}
			return str(m["id"]), nil
		case "ERROR", "EXPIRED":
			return "", fmt.Errorf("Instagram could not process the video: %v", st)
		}
	}
	return "", errors.New("Instagram still processing after 10 minutes")
}

type Account struct {
	Username string `json:"username"`
	Page     string `json:"page"`
	Token    string `json:"token"`
	Picture  string `json:"picture,omitempty"`
}

// Secrets is secrets.json: AI key, Meta app id/secret, connected Instagram accounts and their tokens. Never served by the UI.
type Secrets struct {
	AppID           string             `json:"app_id,omitempty"`
	AppSecret       string             `json:"app_secret,omitempty"`
	ConfigID        string             `json:"config_id,omitempty"`
	AnthropicAPIKey string             `json:"anthropic_api_key,omitempty"`
	AnthropicModel  string             `json:"anthropic_model,omitempty"`
	LLMBaseURL      string             `json:"llm_base_url,omitempty"`
	LLMModel        string             `json:"llm_model,omitempty"`
	LLMAPIKey       string             `json:"llm_api_key,omitempty"`
	Accounts        map[string]Account `json:"accounts,omitempty"`
}

func loadSecrets() (Secrets, error) {
	var s Secrets
	b, err := os.ReadFile(rootPath("secrets.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("secrets.json is not valid JSON (fix or delete it): %w", err)
	}
	return s, nil
}

type AccountCfg struct {
	IGUserID      string   `json:"ig_user_id"`
	TokenEnv      string   `json:"token_env"`
	PostTimes     []string `json:"post_times"`
	CaptionSuffix string   `json:"caption_suffix"`
	MaxPerDay     int      `json:"max_posts_per_day,omitempty"` // cap over every product using this account; default 3
}

func account(product string) (*AccountCfg, error) {
	b, err := os.ReadFile(rootPath("products", product, "account.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a AccountCfg
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("products/%s/account.json: %w", product, err)
	}
	if a.PostTimes == nil {
		a.PostTimes = []string{"12:00", "19:00"}
	}
	if a.MaxPerDay <= 0 {
		a.MaxPerDay = 3
	}
	return &a, nil
}

func postJob(con *sql.DB, job map[string]any, acc *AccountCfg, dryRun bool) error {
	product := str(job["product"])
	caption := str(job["caption"]) + acc.CaptionSuffix
	if dryRun {
		fmt.Printf("%s: would post %s\n%s\n\n", product, str(job["video"]), caption)
		return nil
	}
	sec, err := loadSecrets()
	if err != nil {
		return err
	}
	env := acc.TokenEnv
	if env == "" {
		env = "IG_TOKEN"
	}
	token := sec.Accounts[acc.IGUserID].Token // connected in the web UI
	if token == "" {
		token = os.Getenv(env)
	}
	if token == "" {
		return fmt.Errorf("%s: connect its Instagram account in the web UI (or set %s)", product, env)
	}
	if why, err := preflight(con, acc, token, job, caption); why != "" || err != nil {
		fmt.Printf("%s: not posting now: %s\n", product, why)
		return err
	}
	media, err := publish(acc, token, str(job["video"]), caption)
	if err != nil {
		holdOnError(con, acc.IGUserID, err)
		con.Exec("update jobs set note=? where id=?", head("post failed: "+err.Error(), 1000), job["id"])
		fmt.Printf("%s: post FAILED, will retry next run: %v\n", product, err)
		return nil
	}
	_, err = con.Exec("update jobs set status='posted', media_id=?, posted_at=? where id=?",
		media, time.Now().Format("2006-01-02T15:04:05"), job["id"])
	fmt.Printf("%s: posted %s -> %s\n", product, str(job["id"]), media)
	return err
}

func post(dryRun bool, jobID string) error {
	con, err := db("")
	if err != nil {
		return err
	}
	defer con.Close()
	now := time.Now()
	if jobID != "" { // post one chosen clip now, ignoring the schedule
		job, err := rowOf(con, "select * from jobs where id=? and status='ready'", jobID)
		if err != nil {
			return err
		}
		var acc *AccountCfg
		if job != nil {
			if acc, err = account(str(job["product"])); err != nil {
				return err
			}
		}
		if acc == nil {
			return fmt.Errorf("%s: not a ready clip, or its product has no account.json", jobID)
		}
		return postJob(con, job, acc, dryRun)
	}
	files, _ := filepath.Glob(rootPath("products", "*", "account.json"))
	for _, f := range files {
		product := filepath.Base(filepath.Dir(f))
		acc, err := account(product)
		if err != nil {
			return err
		}
		var today int
		con.QueryRow("select count(*) from jobs where product=? and status='posted' and posted_at>=?",
			product, now.Format("2006-01-02")).Scan(&today)
		if today >= slotsDue(acc.PostTimes, now) {
			continue
		}
		job, err := rowOf(con, "select * from jobs where product=? and status='ready' order by id limit 1", product)
		if err != nil {
			return err
		}
		if job == nil {
			fmt.Printf("%s: slot due but no ready clips - run plan + render\n", product)
			continue
		}
		if !dryRun {
			d := postJitter()
			fmt.Printf("%s: posting in %s (natural timing)\n", product, d.Round(time.Second))
			time.Sleep(d)
		}
		if err := postJob(con, job, acc, dryRun); err != nil {
			return err
		}
	}
	return nil
}

func status() error {
	con, err := db("")
	if err != nil {
		return err
	}
	defer con.Close()
	rows, err := rowsOf(con, "select product, status, count(*) n from jobs group by 1,2 order by 1,2")
	if err != nil {
		return err
	}
	for _, r := range rows {
		fmt.Printf("%-24s%-12s%s\n", str(r["product"]), str(r["status"]), str(r["n"]))
	}
	q, err := quota(con)
	if err != nil {
		return err
	}
	paused := ""
	if q.PausedUntil != nil {
		paused = " | PAUSED: " + str(deref(q.PauseReason))
	}
	fmt.Printf("\nKaggle: %v GPU h used, ~%v left, resets %s | mode: %s%s\n", q.HoursUsed, q.HoursLeft, fmtTS(q.ResetsAt), q.Mode, paused)
	return nil
}

var commands = map[string]bool{"plan": true, "render": true, "post": true, "status": true, "resume": true, "serve": true}

func run(args []string) error {
	if len(args) == 0 || !commands[args[0]] {
		return errors.New("usage: dropship-agent plan <product> [--n 10] | render | post [--dry-run] [--job ID] | status | resume | serve")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "plan":
		n := fs.Int("n", 10, "number of clips")
		rest, product := args[1:], ""
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			product, rest = rest[0], rest[1:]
		}
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if product == "" {
			product = fs.Arg(0)
		}
		if product == "" {
			return errors.New("usage: dropship-agent plan <product> [--n 10]")
		}
		return plan(product, *n)
	case "post":
		dry := fs.Bool("dry-run", false, "show what would be posted")
		job := fs.String("job", "", "post this ready clip now")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return post(*dry, *job)
	case "render":
		return render()
	case "status":
		return status()
	case "resume": // clear a quota pause (when Kaggle shows hours left sooner than expected)
		con, err := db("")
		if err != nil {
			return err
		}
		defer con.Close()
		return kvDel(con, "paused_until")
	}
	return serve()
}

func main() {
	if err := loadConfig(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
