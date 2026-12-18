// Local web UI for dropship-agent:  dropship-agent serve  ->  http://localhost:8765
// Only listens on this PC. Long jobs (plan, render, post) run as `dropship-agent` subprocesses, one at a time.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const (
	REDIRECT = "http://localhost:8765/auth/callback" // add this exact URL in the Meta app's Facebook Login settings
	SCOPES   = "instagram_basic,instagram_content_publish,pages_show_list,pages_read_engagement,business_management"
)

var (
	NAME  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	TYPES = map[string]string{".html": "text/html; charset=utf-8", ".mp4": "video/mp4", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png"}

	mu     sync.Mutex
	task   = map[string]any{"name": nil, "started": nil}
	states = map[string]bool{} // one-time OAuth state values (CSRF protection)
)

func logPath() string { return rootPath("app.log") }

// start runs dropship-agent commands one after another in the background; false if something is already running.
func start(name string, cmds [][]string) bool {
	mu.Lock()
	if task["name"] != nil {
		mu.Unlock()
		return false
	}
	task["name"], task["started"] = name, unixNow()
	mu.Unlock()
	go func() {
		defer func() { mu.Lock(); task["name"], task["started"] = nil, nil; mu.Unlock() }()
		log, err := os.OpenFile(logPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer log.Close()
		exe, _ := os.Executable()
		for _, c := range cmds {
			fmt.Fprintf(log, "\n$ dropship-agent %s  (%s)\n", strings.Join(c, " "), time.Now().Format("15:04:05"))
			cmd := exec.Command(exe, c...)
			cmd.Dir, cmd.Stdout, cmd.Stderr = ROOT, log, log
			if err := cmd.Run(); err != nil {
				fmt.Fprintf(log, "!! failed (%v); stopped here\n", err)
				break
			}
		}
	}()
	return true
}

// rel turns an absolute project path into the posix path /file serves; "" if it is outside the project.
func rel(p string) string {
	abs, _ := filepath.Abs(p)
	r, err := filepath.Rel(ROOT, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(r)
}

func state() (map[string]any, error) {
	products := []map[string]any{}
	ents, _ := os.ReadDir(rootPath("products"))
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		d := rootPath("products", e.Name())
		var photo any
		if found, _ := filepath.Glob(filepath.Join(d, "photo.*")); len(found) > 0 {
			photo = rel(found[0])
		}
		notes, _ := os.ReadFile(filepath.Join(d, "notes.txt"))
		acc, err := account(e.Name())
		if err != nil {
			return nil, err
		}
		products = append(products, map[string]any{"name": e.Name(), "photo": photo, "notes": string(notes), "account": acc})
	}
	con, err := db("")
	if err != nil {
		return nil, err
	}
	defer con.Close()
	jobs, err := rowsOf(con, "select * from jobs order by id desc")
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		for _, k := range []string{"video", "raw"} {
			if p := str(j[k]); p != "" {
				if _, err := os.Stat(p); err == nil && rel(p) != "" {
					j[k] = rel(p)
				}
			}
		}
	}
	log := []string{}
	if b, err := os.ReadFile(logPath()); err == nil {
		log = strings.Split(strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n")
		log = log[max(0, len(log)-120):]
	}
	var cfg map[string]any
	b, err := os.ReadFile(rootPath("config.json"))
	if err != nil {
		return nil, err
	}
	json.Unmarshal(b, &cfg)
	sec, err := loadSecrets()
	if err != nil {
		return nil, err
	}
	accounts := []map[string]any{}
	for id, a := range sec.Accounts {
		accounts = append(accounts, map[string]any{"id": id, "username": a.Username, "page": a.Page, "picture": a.Picture, "health": igHealth(con, id)})
	}
	sort.Slice(accounts, func(i, j int) bool { return str(accounts[i]["id"]) < str(accounts[j]["id"]) })
	other := sec.LLMBaseURL != ""
	key, model := sec.AnthropicAPIKey, sec.AnthropicModel
	if model == "" {
		model = MODEL
	}
	if other {
		key, model = sec.LLMAPIKey, sec.LLMModel
	}
	q, err := quota(con)
	if err != nil {
		return nil, err
	}
	mu.Lock()
	t := map[string]any{"name": task["name"], "started": task["started"]}
	mu.Unlock()
	return map[string]any{ // never tokens
		"products": products, "jobs": jobs, "task": t, "log": log, "config": cfg, "quota": q,
		"kaggle": kaggleState(),
		"ig":     map[string]any{"app_set": sec.AppID != "" && sec.AppSecret != "", "redirect": REDIRECT, "app_id": sec.AppID, "accounts": accounts},
		"claude": map[string]any{"set": key != "" || other, "ends": key[max(0, len(key)-4):], "model": model},
	}, nil
}

// key prefix -> (OpenAI-compatible base URL, default model); "" = Claude. First match wins, so "sk-" stays last.
// shortcut: default models age; the user can override with "key model", or add a row here for a new provider
var PROVIDERS = [][3]string{
	{"sk-ant-", "", ""},
	{"nvapi-", "https://integrate.api.nvidia.com/v1", "moonshotai/kimi-k3.1-pro"},
	{"sk-or-", "https://openrouter.ai/api/v1", "openrouter/auto"},
	{"AIza", "https://generativelanguage.googleapis.com/v1beta/openai", "gemini-2.5-flash"},
	{"gsk_", "https://api.groq.com/openai/v1", "meta-llama/llama-4-scout-17b-16e-instruct"},
	{"xai-", "https://api.x.ai/v1", "grok-4"},
	{"sk-", "https://api.openai.com/v1", "gpt-4o"},
}

// parseAIKey reads one field: "key", "key model", "base_url key model" or "base_url model" (no-key local server).
func parseAIKey(text string) (key, baseURL, model string, err error) {
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return "", "", "", nil
	}
	if strings.HasPrefix(parts[0], "http://") || strings.HasPrefix(parts[0], "https://") {
		if len(parts) != 2 && len(parts) != 3 {
			return "", "", "", errors.New("with a base URL, write: base_url key model (or base_url model with no key)")
		}
		if len(parts) == 3 {
			key = parts[1]
		}
		return key, parts[0], parts[len(parts)-1], nil
	}
	if len(parts) > 2 {
		return "", "", "", errors.New("write: key, or key model")
	}
	for _, p := range PROVIDERS {
		if strings.HasPrefix(parts[0], p[0]) {
			model = p[2]
			if len(parts) == 2 {
				model = parts[1]
			}
			return parts[0], p[1], model, nil
		}
	}
	return "", "", "", errors.New("could not tell the provider from this key (known: sk-ant- Claude, nvapi- NVIDIA/Kimi, sk- OpenAI, " +
		"AIza Gemini, sk-or- OpenRouter, gsk_ Groq, xai- xAI). For another API write: base_url key model")
}

func saveClaudeKey(key, baseURL, model string) error {
	sec, err := loadSecrets()
	if err != nil {
		return err
	}
	if strings.HasPrefix(key, "sk-ant-") && strings.Contains(baseURL, "anthropic.com") {
		baseURL = "" // a Claude key always goes through the Claude SDK, not the OpenAI-compatible path
	}
	switch {
	case baseURL != "": // any OpenAI-compatible provider; key may be empty for local servers like Ollama
		if !(strings.HasPrefix(baseURL, "http://") || strings.HasPrefix(baseURL, "https://")) || model == "" {
			return errors.New("give the API base URL (http...) and the model name")
		}
		req, _ := http.NewRequest("GET", strings.TrimRight(baseURL, "/")+"/models", nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		r, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			return errors.New("could not reach that API base URL; check it and your internet")
		}
		r.Body.Close()
		if r.StatusCode == 401 || r.StatusCode == 403 {
			return errors.New("the provider rejected this key; check you copied all of it")
		}
		sec.LLMBaseURL, sec.LLMModel, sec.LLMAPIKey = baseURL, model, key
	case key == "": // empty = remove; falls back to ANTHROPIC_API_KEY / ant auth login
		sec.AnthropicAPIKey, sec.AnthropicModel, sec.LLMBaseURL, sec.LLMModel, sec.LLMAPIKey = "", "", "", "", ""
	default:
		if !strings.HasPrefix(key, "sk-ant-") {
			return errors.New("that does not look like a Claude API key (it starts with sk-ant-)")
		}
		client := anthropic.NewClient(option.WithAPIKey(key))
		ctx := context.Background()
		if model != "" { // free check that key (and model) work
			_, err = client.Models.Get(ctx, model, anthropic.ModelGetParams{})
		} else {
			_, err = client.Models.List(ctx, anthropic.ModelListParams{})
		}
		var apierr *anthropic.Error
		switch {
		case err == nil:
		case errors.As(err, &apierr) && apierr.StatusCode == 404:
			return fmt.Errorf("Anthropic has no model '%s'; use an id like claude-sonnet-5-5 or claude-opus-5-5", model)
		case errors.As(err, &apierr) && apierr.StatusCode == 401:
			return errors.New("Anthropic rejected this key; check you copied all of it")
		case errors.As(err, &apierr) && apierr.StatusCode == 403:
			return errors.New("this key has no permission to use the API")
		case errors.As(err, &apierr):
			return fmt.Errorf("Anthropic error %d while checking the key; try again", apierr.StatusCode)
		default:
			return errors.New("could not reach Anthropic to check the key; check your internet")
		}
		// a Claude key switches back to Claude
		sec.LLMBaseURL, sec.LLMModel, sec.LLMAPIKey = "", "", ""
		sec.AnthropicAPIKey, sec.AnthropicModel = key, model
	}
	return saveSecrets(sec)
}

func saveSecrets(sec Secrets) error {
	return writeJSON(rootPath("secrets.json"), sec, " ")
}

func saveMetaApp(b map[string]any) error {
	sec, err := loadSecrets()
	if err != nil {
		return err
	}
	get := func(k string) string { s, _ := b[k].(string); return strings.TrimSpace(s) }
	newID, newSecret, newConfig := get("app_id"), get("app_secret"), get("config_id")
	appID, secret := sec.AppID, sec.AppSecret
	if newID != "" {
		appID = newID
	}
	if newSecret != "" {
		secret = newSecret
	}
	if newID != "" {
		if _, err := strconv.ParseUint(appID, 10, 64); err != nil {
			return errors.New("App ID is only digits: copy it from App settings → Basic")
		}
	}
	if newID != "" || newSecret != "" {
		if appID == "" || secret == "" {
			return errors.New("paste both the App ID and the App secret")
		}
		// free check: Meta only issues an app token for a matching id + secret
		_, err := graph("oauth/access_token", url.Values{"client_id": {appID}, "client_secret": {secret}, "grant_type": {"client_credentials"}})
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return errors.New("could not reach Meta to check the app; check your internet")
		}
		if err != nil {
			return errors.New("Meta rejected this App ID / App secret pair: re-copy both from App settings → Basic")
		}
	}
	if newID != "" {
		sec.AppID = newID
	}
	if newSecret != "" {
		sec.AppSecret = newSecret
	}
	if newConfig != "" {
		sec.ConfigID = newConfig
	}
	return saveSecrets(sec)
}

// graph is a variable so tests can stand in for Meta.
var graph = func(path string, params url.Values) (map[string]any, error) {
	r, err := (&http.Client{Timeout: 60 * time.Second}).Get(GRAPH + "/" + path + "?" + params.Encode())
	if err != nil {
		return nil, redact(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 {
		return nil, graphErr(r.StatusCode, raw)
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

// connect: OAuth code -> long-lived user token -> one non-expiring Page token per Instagram business account.
func connect(code string) (map[string]Account, error) {
	sec, err := loadSecrets()
	if err != nil {
		return nil, err
	}
	app := func(extra url.Values) url.Values {
		extra.Set("client_id", sec.AppID)
		extra.Set("client_secret", sec.AppSecret)
		return extra
	}
	short, err := graph("oauth/access_token", app(url.Values{"redirect_uri": {REDIRECT}, "code": {code}}))
	if err != nil {
		return nil, err
	}
	long, err := graph("oauth/access_token", app(url.Values{"grant_type": {"fb_exchange_token"}, "fb_exchange_token": {str(short["access_token"])}}))
	if err != nil {
		return nil, err
	}
	pages, err := graph("me/accounts", url.Values{"access_token": {str(long["access_token"])}, "limit": {"100"},
		"fields": {"name,access_token,instagram_business_account{id,username,profile_picture_url}"}})
	if err != nil {
		return nil, err
	}
	found := map[string]Account{}
	data, _ := pages["data"].([]any)
	for _, p := range data {
		page, _ := p.(map[string]any)
		iba, _ := page["instagram_business_account"].(map[string]any)
		if iba == nil {
			continue
		}
		user := str(iba["username"])
		if user == "" {
			user = "?"
		}
		found[str(iba["id"])] = Account{Username: user, Page: str(page["name"]), Token: str(page["access_token"]), Picture: str(iba["profile_picture_url"])}
	}
	if sec.Accounts == nil {
		sec.Accounts = map[string]Account{}
	}
	for id, a := range found {
		sec.Accounts[id] = a
	}
	if err := saveSecrets(sec); err != nil {
		return found, err
	}
	con, err := db("")
	if err != nil {
		return found, err
	}
	defer con.Close()
	for id := range found { // fresh token: lift a "log in again" pause; the UI re-tests accounts without health
		if h := getHold(con, id); h != nil && h.Auth {
			kvDel(con, "ig_hold:"+id)
		}
		kvDel(con, "ig_health:"+id)
	}
	return found, nil
}

func saveProduct(b map[string]any) error {
	name, _ := b["name"].(string)
	if !NAME.MatchString(name) {
		return errors.New("product name: lowercase letters, digits and dashes only (e.g. desk-lamp)")
	}
	acc, _ := b["account"].(map[string]any)
	pt, _ := acc["post_times"].(string)
	var times []string
	for _, t := range strings.Split(pt, ",") {
		if t = strings.TrimSpace(t); t != "" {
			if _, err := time.Parse("15:04", t); err != nil { // refused before anything is written
				return fmt.Errorf("post time %q: use HH:MM, e.g. 12:00, 19:00", t)
			}
			times = append(times, t)
		}
	}
	d := rootPath("products", name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	notes, _ := b["notes"].(string)
	if err := os.WriteFile(filepath.Join(d, "notes.txt"), []byte(notes), 0o644); err != nil {
		return err
	}
	if id, _ := acc["ig_user_id"].(string); id != "" {
		env, _ := acc["token_env"].(string)
		if env == "" {
			env = "IG_TOKEN"
		}
		if times == nil {
			times = []string{"12:00", "19:00"}
		}
		suffix, _ := acc["caption_suffix"].(string)
		perDay := int(num(acc["max_posts_per_day"]))
		if perDay < 0 || perDay > 25 {
			return errors.New("max posts per day: 1-25 (0 = default 3)")
		}
		return writeJSON(filepath.Join(d, "account.json"), AccountCfg{strings.TrimSpace(id), env, times, suffix, perDay}, " ")
	}
	return nil
}

func updateJob(b map[string]any) error {
	con, err := db("")
	if err != nil {
		return err
	}
	defer con.Close()
	job, err := rowOf(con, "select * from jobs where id=?", str(b["id"]))
	if err != nil {
		return err
	}
	if job == nil {
		return errors.New("unknown clip")
	}
	id, status, oldHook, raw := str(job["id"]), str(job["status"]), str(job["hook"]), str(job["raw"])
	hook, caption, action := oldHook, str(job["caption"]), "save"
	if v, ok := b["hook"].(string); ok {
		hook = v
	}
	if v, ok := b["caption"].(string); ok {
		caption = v
	}
	if v, ok := b["action"].(string); ok {
		action = v
	}
	rawOK := false
	if raw != "" {
		_, err := os.Stat(raw)
		rawOK = err == nil
	}
	if action == "approve" && !rawOK {
		return errors.New("the raw clip for this job is gone (out/ folder cleaned?); discard it instead")
	}
	newStatus, video := status, job["video"]
	if action == "discard" {
		newStatus = "discarded"
	} else if action == "reject" && (status == "review" || status == "ready") {
		newStatus, video = "rejected", nil
	} else if (action == "approve" || action == "save") && rawOK &&
		(action == "approve" && (status == "rejected" || status == "review") || status == "ready" && hook != oldHook) {
		final := rootPath("ready", str(job["product"]), id+".mp4")
		if err := edit(raw, hook, final); err != nil { // re-burn the hook into the Reel before saving anything
			return err
		}
		newStatus, video = "ready", final
	}
	_, err = con.Exec("update jobs set hook=?, caption=?, status=?, video=? where id=?", hook, caption, newStatus, video, id)
	return err
}

func send(w http.ResponseWriter, code int, body []byte, ctype string) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	w.Write(body)
}

func sendJSON(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	send(w, code, b, "application/json")
}

func page(w http.ResponseWriter, msg string) {
	send(w, 200, []byte(`<!DOCTYPE html><meta charset="utf-8"><title>dropship-agent</title><body style="font:16px system-ui;`+
		`background:#0f1115;color:#e7e9ee;padding:40px"><p>`+html.EscapeString(msg)+`</p><p><a style="color:#7c5cff" `+
		`href="http://localhost:8765/">Back to the app</a></p>`), TYPES[".html"])
}

func doGet(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch r.URL.Path {
	case "/":
		b, err := os.ReadFile(rootPath("index.html"))
		if err != nil {
			sendJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		send(w, 200, b, TYPES[".html"])
	case "/api/state":
		st, err := state()
		if err != nil {
			sendJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		sendJSON(w, 200, st)
	case "/file": // only project media
		p, err := filepath.EvalSymlinks(rootPath(filepath.FromSlash(q.Get("p"))))
		root, _ := filepath.EvalSymlinks(ROOT)
		r, _ := filepath.Rel(root, p)
		ctype, okType := TYPES[strings.ToLower(filepath.Ext(p))]
		fi, statErr := os.Stat(p)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) ||
			!okType || statErr != nil || !fi.Mode().IsRegular() {
			sendJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		b, err := os.ReadFile(p)
		if err != nil {
			sendJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		send(w, 200, b, ctype)
	case "/auth/start":
		sec, err := loadSecrets()
		if err != nil || sec.AppID == "" {
			page(w, "Save your Meta app id and secret in the UI first.")
			return
		}
		nb := make([]byte, 16)
		rand.Read(nb)
		nonce := base64.RawURLEncoding.EncodeToString(nb)
		mu.Lock()
		states[nonce] = true
		mu.Unlock()
		v := url.Values{"client_id": {sec.AppID}, "redirect_uri": {REDIRECT}, "state": {nonce}, "response_type": {"code"}}
		if sec.ConfigID != "" {
			v.Set("config_id", sec.ConfigID)
		} else {
			v.Set("scope", SCOPES)
		}
		w.Header().Set("Location", "https://www.facebook.com/v27.0/dialog/oauth?"+v.Encode())
		w.WriteHeader(302)
	case "/auth/callback":
		mu.Lock()
		ok := states[q.Get("state")]
		delete(states, q.Get("state"))
		mu.Unlock()
		if !ok {
			page(w, "Login link expired or not started here. Click Connect again.")
			return
		}
		if !q.Has("code") {
			why := q.Get("error_description")
			if why == "" {
				why = q.Get("error")
			}
			if why == "" {
				why = "cancelled"
			}
			page(w, "Facebook did not log you in: "+why)
			return
		}
		found, err := connect(q.Get("code"))
		if err != nil {
			page(w, "Connecting failed: "+err.Error())
			return
		}
		var names []string
		for _, a := range found {
			names = append(names, "@"+a.Username)
		}
		sort.Strings(names)
		msg := strings.Join(names, ", ")
		if msg == "" {
			msg = "none. Each Instagram account must be a Business account linked to a Facebook Page you manage, and ticked in the login dialog"
		}
		page(w, "Connected Instagram accounts: "+msg)
	default:
		sendJSON(w, 404, map[string]string{"error": "not found"})
	}
}

func doPost(w http.ResponseWriter, r *http.Request) {
	if o := r.Header.Get("Origin"); o != "" && o != "http://localhost:8765" && o != "http://127.0.0.1:8765" {
		sendJSON(w, 403, map[string]string{"error": "requests from other websites are not allowed"}) // CSRF
		return
	}
	const limit = 25_000_000
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if r.ContentLength > limit || len(raw) > limit {
		sendJSON(w, 413, map[string]string{"error": "file too big (max 25 MB)"})
		return
	}
	if err != nil {
		sendJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	code, err := route(r, raw)
	if err != nil {
		sendJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	sendJSON(w, 200, map[string]bool{"ok": true})
}

var errBusy = errors.New("another task is running")

// route handles one POST; it returns the HTTP status to use with an error.
func route(r *http.Request, raw []byte) (int, error) {
	if r.URL.Path == "/api/photo" {
		product := r.URL.Query().Get("product")
		d := rootPath("products", product)
		if fi, err := os.Stat(d); !NAME.MatchString(product) || err != nil || !fi.IsDir() {
			return 400, errors.New("save the product first")
		}
		ext := map[string]string{"image/jpeg": ".jpg", "image/png": ".png"}[r.Header.Get("Content-Type")]
		if ext == "" || len(raw) < 3 || (string(raw[:3]) != "\xff\xd8\xff" && string(raw[:3]) != "\x89PN") {
			return 400, errors.New("photo must be a JPG or PNG")
		}
		old, _ := filepath.Glob(filepath.Join(d, "photo.*"))
		for _, f := range old {
			os.Remove(f)
		}
		return 400, os.WriteFile(filepath.Join(d, "photo"+ext), raw, 0o644)
	}
	b := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &b); err != nil {
			return 400, err
		}
	}
	switch r.URL.Path {
	case "/api/product":
		return 400, saveProduct(b)
	case "/api/job":
		if b["action"] == "post" {
			id, _ := b["id"].(string)
			if id == "" {
				return 400, errors.New("unknown clip")
			}
			if !start("posting "+id, [][]string{{"post", "--job", id}}) {
				return 409, errBusy
			}
			return 200, nil
		}
		return 400, updateJob(b)
	case "/api/igapp":
		return 400, saveMetaApp(b)
	case "/api/igtest": // read-only: profile, publishing limit, token info; result shows in the sidebar
		sec, err := loadSecrets()
		if err != nil {
			return 400, err
		}
		id := str(b["id"])
		if _, ok := sec.Accounts[id]; !ok {
			return 400, errors.New("unknown account")
		}
		con, err := db("")
		if err != nil {
			return 400, err
		}
		defer con.Close()
		igCheck(con, sec, id)
		return 200, nil
	case "/api/kagglecheck":
		kaggleCheck()
		return 200, nil
	case "/api/resume":
		con, err := db("")
		if err != nil {
			return 400, err
		}
		defer con.Close()
		return 400, kvDel(con, "paused_until")
	case "/api/claudekey":
		k, _ := b["key"].(string)
		key, base, model, err := parseAIKey(k)
		if err != nil {
			return 400, err
		}
		return 400, saveClaudeKey(key, base, model)
	case "/api/igdisconnect":
		sec, err := loadSecrets()
		if err != nil {
			return 400, err
		}
		delete(sec.Accounts, str(b["id"]))
		return 400, saveSecrets(sec)
	case "/api/config":
		return 400, setKaggleUsername(strings.TrimSpace(str(b["kaggle_username"])))
	case "/api/run":
		cmd, _ := b["cmd"].(string)
		product, _ := b["product"].(string)
		n := 10
		switch v := b["n"].(type) {
		case float64:
			n = int(v)
		case string:
			var err error
			if n, err = strconv.Atoi(v); err != nil {
				return 400, errors.New("n must be a number")
			}
		}
		ns := strconv.Itoa(n)
		cmds := map[string][][]string{
			"auto": {{"plan", product, "--n", ns}, {"render"}}, // photo -> prompts -> videos, no typing
			"plan": {{"plan", product, "--n", ns}}, "render": {{"render"}}, "post": {{"post"}}, "dry": {{"post", "--dry-run"}},
		}[cmd]
		if cmds == nil || ((cmd == "auto" || cmd == "plan") && !NAME.MatchString(product)) {
			return 400, errors.New("unknown command")
		}
		if !start(strings.TrimSpace(cmd+" "+product), cmds) {
			return 409, errBusy
		}
		return 200, nil
	}
	return 404, errors.New("not found")
}

func handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			doPost(w, r)
		} else {
			doGet(w, r)
		}
	})
}

func serve() error {
	os.MkdirAll(rootPath("products"), 0o755)
	fmt.Println("dropship-agent UI: http://localhost:8765  (Ctrl+C to stop)")
	go kaggleCheck() // connection badges in the sidebar; read-only
	go igCheckAll()
	return http.ListenAndServe("127.0.0.1:8765", handler())
}
