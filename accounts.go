// Account connectivity and ban protection, staying inside Meta's and Kaggle's rules: official APIs only,
// documented limits respected, failures defer to a later slot instead of retrying in a loop.
package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------- Instagram Graph API errors ----------------

// GraphError is Meta's {"error":{code, error_subcode, message, is_transient}} with advice for the user.
type GraphError struct {
	Status, Code, Subcode int
	Msg                   string
	Transient             bool
}

func graphErr(status int, raw []byte) *GraphError {
	var b struct {
		Error struct {
			Message     string `json:"message"`
			Code        int    `json:"code"`
			Subcode     int    `json:"error_subcode"`
			IsTransient bool   `json:"is_transient"`
		} `json:"error"`
	}
	json.Unmarshal(raw, &b)
	msg := b.Error.Message
	if msg == "" {
		msg = head(string(raw), 300)
	}
	return &GraphError{status, b.Error.Code, b.Error.Subcode, msg, b.Error.IsTransient}
}

// Kind: auth (log in again), perm (missing permission), limit (rate/publish limit), blocked (Instagram restricted
// the account), transient (Meta-side hiccup), "" (other, e.g. bad video).
func (e *GraphError) Kind() string {
	switch {
	case e.Code == 190 || e.Code == 102 || e.Subcode == 458 || e.Subcode == 460 || e.Subcode == 463 || e.Subcode == 467:
		return "auth"
	case e.Code == 368 || e.Subcode == 2207051:
		return "blocked"
	case e.Code == 4 || e.Code == 17 || e.Code == 32 || e.Code == 613 || (e.Code >= 80001 && e.Code <= 80099) ||
		e.Subcode == 2207042 || (e.Code == 9 && e.Subcode != 0):
		return "limit"
	case e.Code == 10 || (e.Code >= 200 && e.Code <= 299):
		return "perm"
	case e.Status >= 500 || e.Transient || e.Code == 1 || e.Code == 2:
		return "transient"
	}
	return ""
}

var advice = map[string]string{
	"auth":      "the Instagram login expired or was revoked: click Connect Instagram accounts again",
	"perm":      "the Meta app lacks a permission: reconnect and keep every permission ticked (in development mode only people with a role on the app can log in)",
	"limit":     "Instagram rate/posting limit reached: posting for this account waits and resumes by itself",
	"blocked":   "Instagram restricted actions on this account: posting paused 24 h; check the Instagram app's notifications",
	"transient": "Meta-side hiccup: retried later",
}

func (e *GraphError) Error() string {
	s := fmt.Sprintf("Instagram %d (code %d/%d): %s", e.Status, e.Code, e.Subcode, e.Msg)
	if a := advice[e.Kind()]; a != "" {
		s += " -> " + a
	}
	return s
}

func errKind(err error) string {
	var ge *GraphError
	if errors.As(err, &ge) {
		return ge.Kind()
	}
	return ""
}

// redact drops the query (access_token, client_secret) from net/http errors before they reach logs or the page.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, e := url.Parse(ue.URL); e == nil {
			u.RawQuery = ""
			ue.URL = u.String()
		}
	}
	return err
}

// backoff: base·2^try plus up to 50% random jitter, so retries never line up.
func backoff(try int, base time.Duration) time.Duration {
	d := base << try
	return d + rand.N(d/2+1)
}

var appUsage atomic.Int64 // highest % in Meta's X-App-Usage / X-Business-Use-Case-Usage headers seen last

var usageNum = regexp.MustCompile(`"(?:call_count|total_cputime|total_time)":\s*(\d+)`)

func noteUsage(h http.Header) {
	hi := int64(0)
	for _, m := range usageNum.FindAllStringSubmatch(h.Get("X-App-Usage")+h.Get("X-Business-Use-Case-Usage"), -1) {
		var n int64
		fmt.Sscan(m[1], &n)
		hi = max(hi, n)
	}
	appUsage.Store(hi)
}

// ig calls the Graph API; GETs are retried twice on transient errors (POSTs never: a retried publish could double-post).
// A variable so tests can stand in for Meta.
var ig = func(method, endpoint, token string, query, form url.Values) (map[string]any, error) {
	for try := 0; ; try++ {
		out, err := igOnce(method, endpoint, token, query, form)
		var ue *url.Error
		if err == nil || method != "GET" || try == 2 || (errKind(err) != "transient" && !errors.As(err, &ue)) {
			return out, err
		}
		time.Sleep(backoff(try, 2*time.Second))
	}
}

// ---------------- Instagram: before each post ----------------

// hold = "do not post to this account until"; set after a limit/block/login error, cleared by reconnecting.
type hold struct {
	Until float64 `json:"until"`
	Why   string  `json:"why"`
	Auth  bool    `json:"auth,omitempty"`
}

func getHold(con *sql.DB, id string) *hold {
	v, ok := kvGet(con, "ig_hold:"+id)
	var h hold
	if !ok || json.Unmarshal([]byte(v), &h) != nil || h.Until < unixNow() {
		return nil
	}
	return &h
}

func setHold(con *sql.DB, id string, d time.Duration, why string, auth bool) {
	b, _ := json.Marshal(hold{unixNow() + d.Seconds(), why, auth})
	kvSet(con, "ig_hold:"+id, string(b))
}

// holdOnError pauses an account after an error that retrying soon would only make worse.
func holdOnError(con *sql.DB, id string, err error) {
	var ge *GraphError
	if !errors.As(err, &ge) {
		return
	}
	switch ge.Kind() {
	case "auth", "perm":
		setHold(con, id, 30*24*time.Hour, ge.Error(), true)
	case "blocked":
		setHold(con, id, 24*time.Hour, ge.Error(), false)
	case "limit":
		d := time.Hour
		if ge.Subcode == 2207042 { // 24h publishing limit
			d = 6 * time.Hour
		}
		setHold(con, id, d, ge.Error(), false)
	}
}

// postedLast24h counts posts to one Instagram account over every product that uses it.
func postedLast24h(con *sql.DB, igID string, now time.Time) int {
	files, _ := filepath.Glob(rootPath("products", "*", "account.json"))
	n := 0
	for _, f := range files {
		p := filepath.Base(filepath.Dir(f))
		if a, err := account(p); err == nil && a != nil && a.IGUserID == igID {
			var c int
			con.QueryRow("select count(*) from jobs where product=? and status='posted' and posted_at>=?",
				p, now.Add(-24*time.Hour).Format("2006-01-02T15:04:05")).Scan(&c)
			n += c
		}
	}
	return n
}

func publishLimit(acc *AccountCfg, token string) (used, total int, err error) {
	l, err := ig("GET", GRAPH+"/"+acc.IGUserID+"/content_publishing_limit", token, url.Values{"fields": {"config,quota_usage"}}, nil)
	if err != nil {
		return 0, 0, err
	}
	data, _ := l["data"].([]any)
	if len(data) == 0 {
		return 0, 0, nil
	}
	d, _ := data[0].(map[string]any)
	cfg, _ := d["config"].(map[string]any)
	return int(num(d["quota_usage"])), int(num(cfg["quota_total"])), nil
}

// preflight returns why this job must not be posted now ("" = go ahead). Only read calls are made.
// A caption already among the account's latest posts is marked posted instead of being posted twice.
func preflight(con *sql.DB, acc *AccountCfg, token string, job map[string]any, caption string) (string, error) {
	id := acc.IGUserID
	if h := getHold(con, id); h != nil {
		return fmt.Sprintf("on hold until %s: %s", fmtTS(h.Until), h.Why), nil
	}
	if n := postedLast24h(con, id, time.Now()); n >= acc.MaxPerDay {
		return fmt.Sprintf("%d posts in the last 24 h (max_posts_per_day %d)", n, acc.MaxPerDay), nil
	}
	used, total, err := publishLimit(acc, token)
	if err != nil {
		holdOnError(con, id, err)
		return err.Error(), nil
	}
	if total > 0 && used >= total {
		return fmt.Sprintf("Instagram's 24 h publishing limit is used (%d/%d)", used, total), nil
	}
	if u := appUsage.Load(); u >= 90 {
		setHold(con, id, time.Hour, fmt.Sprintf("Meta API usage at %d%%", u), false)
		return fmt.Sprintf("Meta API usage at %d%%: waiting an hour", u), nil
	}
	recent, err := ig("GET", GRAPH+"/"+id+"/media", token, url.Values{"fields": {"id,caption"}, "limit": {"5"}}, nil)
	if err != nil {
		holdOnError(con, id, err)
		return err.Error(), nil
	}
	data, _ := recent["data"].([]any)
	for _, m := range data {
		m, _ := m.(map[string]any)
		if strings.TrimSpace(str(m["caption"])) == strings.TrimSpace(caption) {
			_, err := con.Exec("update jobs set status='posted', media_id=?, posted_at=?, note=? where id=?", str(m["id"]),
				time.Now().Format("2006-01-02T15:04:05"), "already on Instagram with this caption: not posted again", job["id"])
			return "already on Instagram with this caption (marked posted, not reposted)", err
		}
	}
	return "", nil
}

// postJitter spreads scheduled posts over a few minutes so they do not go out at the same second every day.
var postJitter = func() time.Duration { return rand.N(10 * time.Minute) }

// ---------------- Instagram: connection health (Test button + once when the UI starts) ----------------

var NEED_SCOPES = []string{"instagram_basic", "instagram_content_publish", "pages_read_engagement"}

// igCheck reads the profile, publishing limit and token info (posts nothing) and stores the result for the UI.
func igCheck(con *sql.DB, sec Secrets, id string) map[string]any {
	tok := sec.Accounts[id].Token
	res := map[string]any{"checked": unixNow()}
	save := func() map[string]any {
		res["ok"] = res["problem"] == nil
		if res["ok"] == true {
			if h := getHold(con, id); h != nil && h.Auth {
				kvDel(con, "ig_hold:"+id)
			}
		}
		b, _ := json.Marshal(res)
		kvSet(con, "ig_health:"+id, string(b))
		return res
	}
	fail := func(err error) map[string]any {
		res["problem"], res["reconnect"] = err.Error(), errKind(err) == "auth" || errKind(err) == "perm"
		return save()
	}
	if tok == "" {
		return fail(errors.New("no token saved: click Connect Instagram accounts"))
	}
	p, err := ig("GET", GRAPH+"/"+id, tok, url.Values{"fields": {"username,profile_picture_url"}}, nil)
	if err != nil {
		return fail(err)
	}
	res["username"], res["picture"] = p["username"], p["profile_picture_url"]
	used, total, err := publishLimit(&AccountCfg{IGUserID: id}, tok)
	if err != nil {
		return fail(err)
	}
	res["quota"] = fmt.Sprintf("%d/%d posts in 24 h", used, total)
	if sec.AppID == "" || sec.AppSecret == "" {
		return save()
	}
	d, err := ig("GET", GRAPH+"/debug_token", sec.AppID+"|"+sec.AppSecret, url.Values{"input_token": {tok}}, nil)
	if err != nil {
		return save() // the profile read worked; token details are a bonus
	}
	info, _ := d["data"].(map[string]any)
	if info["is_valid"] == false {
		res["reconnect"] = true
		return fail(errors.New("token no longer valid: click Connect Instagram accounts"))
	}
	have := map[string]bool{}
	scopes, _ := info["scopes"].([]any)
	for _, s := range scopes {
		have[str(s)] = true
	}
	for _, s := range NEED_SCOPES {
		if len(scopes) > 0 && !have[s] {
			res["reconnect"] = true
			return fail(fmt.Errorf("permission %s not granted: reconnect and keep every permission ticked", s))
		}
	}
	for _, k := range []string{"expires_at", "data_access_expires_at"} { // 0 = never
		if t := num(info[k]); t > 0 && t < unixNow()+14*86400 {
			res["warn"] = "access ends " + fmtTS(t) + ": click Connect Instagram accounts before then"
		}
	}
	return save()
}

func igHealth(con *sql.DB, id string) map[string]any {
	var h map[string]any
	if v, ok := kvGet(con, "ig_health:"+id); ok {
		json.Unmarshal([]byte(v), &h)
	}
	if hd := getHold(con, id); hd != nil {
		if h == nil {
			h = map[string]any{}
		}
		h["hold"] = fmt.Sprintf("posting paused until %s: %s", fmtTS(hd.Until), hd.Why)
	}
	return h
}

// igCheckAll runs igCheck for every connected account (the UI calls it once at start).
func igCheckAll() {
	sec, err := loadSecrets()
	if err != nil || len(sec.Accounts) == 0 {
		return
	}
	con, err := db("")
	if err != nil {
		return
	}
	defer con.Close()
	for id := range sec.Accounts {
		igCheck(con, sec, id)
	}
}

// ---------------- Kaggle ----------------

// kaggleFix is the one-line fix for a Kaggle CLI error, "" if unknown (worded to never trip the GPU-limit detector).
func kaggleFix(err error) string {
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "401 client error") || strings.Contains(s, "unauthorized"):
		return "Kaggle login missing or expired: run `kaggle auth login` in a terminal"
	case strings.Contains(s, "403 client error") || strings.Contains(s, "forbidden"):
		return "Kaggle refused (403): phone-verify your account at kaggle.com/settings and check kaggle_username matches the logged-in CLI user"
	case kaggleBusy(err):
		return "Kaggle rate limit (429): retried with backoff; try again in a few minutes"
	}
	return ""
}

func kaggleHint(err error) error {
	if err == nil {
		return nil
	}
	if f := kaggleFix(err); f != "" {
		return fmt.Errorf("%w\n-> %s", err, f)
	}
	return err
}

func kaggleBusy(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "429 client error") || strings.Contains(s, "too many requests")
}

var kaggleWait = func(try int) { time.Sleep(backoff(try, 30*time.Second)) }

var (
	kagMu   sync.Mutex
	kagInfo map[string]any
)

var kagUser = regexp.MustCompile(`(?m)^- username: (\S+)`)

// kaggleCheck: is the CLI installed and logged in, as whom (one cheap read call). Fills kaggle_username if empty.
func kaggleCheck() map[string]any {
	res := map[string]any{"checked": unixNow()}
	done := func() map[string]any {
		res["ok"] = res["problem"] == nil
		kagMu.Lock()
		kagInfo = res
		kagMu.Unlock()
		return res
	}
	login := "In a terminal run: kaggle auth login  (or save the API token from kaggle.com/settings → API to %USERPROFILE%\\.kaggle\\)"
	if _, err := exec.LookPath("kaggle"); err != nil {
		res["problem"], res["fix"] = "Kaggle CLI not installed", "In a terminal run: pip install kaggle   then: kaggle auth login"
		return done()
	}
	out, _ := sh("", "kaggle", "config", "view")
	m := kagUser.FindStringSubmatch(out)
	if m == nil || m[1] == "None" {
		res["problem"], res["fix"] = "Kaggle CLI is not logged in", login
		return done()
	}
	user := m[1]
	res["username"] = user
	if _, err := sh("", "kaggle", "kernels", "list", "--mine", "--page-size", "1"); err != nil {
		res["problem"], res["fix"] = "Kaggle rejected the check: "+head(err.Error(), 300), login
		if f := kaggleFix(err); f != "" {
			res["fix"] = f
		}
		return done()
	}
	if k := CFG.KaggleUsername; k == "" || k == "YOUR_KAGGLE_USERNAME" {
		if err := setKaggleUsername(user); err != nil {
			res["problem"] = "could not save kaggle_username: " + err.Error()
		}
	} else if !strings.EqualFold(k, user) {
		res["warn"] = fmt.Sprintf("config says %s but the CLI is logged in as %s: renders run as %s", k, user, user)
	}
	return done()
}

func setKaggleUsername(user string) error {
	var cfg map[string]any
	raw, err := os.ReadFile(rootPath("config.json"))
	if err == nil {
		err = json.Unmarshal(raw, &cfg)
	}
	if err != nil {
		return err
	}
	cfg["kaggle_username"] = user
	if err := writeJSON(rootPath("config.json"), cfg, "  "); err != nil {
		return err
	}
	return loadConfig()
}

func kaggleState() map[string]any {
	kagMu.Lock()
	defer kagMu.Unlock()
	return kagInfo
}
