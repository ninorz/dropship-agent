# dropship-agent

Product photo → Claude writes N clip ideas → Kaggle's free GPU renders them (LTX-Video, **image-to-video**,
so the clip starts from your real photo) → Claude rejects clips where the product got warped → ffmpeg makes
1080×1920 Reels with the hook on top → the official Instagram API posts them on a schedule, one account per product.

```
products/<product>/photo.jpg      the product photo (plain background works best)
products/<product>/notes.txt      optional: price, audience, selling points
products/<product>/account.json   which Instagram account + when to post
music/*.mp3                       optional royalty-free tracks (one picked at random per Reel)
ready/<product>/*.mp4             finished Reels       state.db  every clip and its status
```

## Build (once, and after changing the code)
Needs Go 1.24+ (`winget install GoLang.Go`), ffmpeg on PATH (`winget install Gyan.FFmpeg`; until then the
ffmpeg from the old Python setup is used), and the Kaggle CLI (`pip install kaggle`, it is a Python tool).
```
go build -o dropship-agent.exe .
```

## Web UI (easiest)
```
dropship-agent serve   # then open http://localhost:8765  (only reachable from this PC; use localhost for Instagram login)
```
New product → drop the photo → name, notes, Instagram account → **Auto-generate videos from photo**.
Auto = Claude reads the photo and writes the image-to-video prompts, hooks and captions itself, then Kaggle
renders and the clips wait in *Clips* with status **review**. You check each one: **Approve** (ffmpeg burns the
hook in and it becomes a ready Reel) or **Not approved**; edit hook/caption first if you like, then **Post now**.
Scheduled posting still runs from Task Scheduler (below), with or without the UI open.

## Command line
```
dropship-agent plan desk-lamp --n 10   # ~1 Claude call; writes 10 clip ideas
dropship-agent render                  # all planned clips, all products, one Kaggle run (waits; Ctrl+C safe, rerun resumes)
dropship-agent post --dry-run          # shows what would go out now
dropship-agent post                    # posts what is due (run hourly by Task Scheduler, below)
dropship-agent status
```
Clips you mark not approved stay in `state.db` (`status`); their raw video is in `out/` and you can still approve them later.

Render speed: the padded photos and prompts travel inside the pushed notebook (`JOBS_INLINE` in its Settings cell),
so there is no dataset upload to wait for (only a batch over ~20 MB of photos still uses the `dropship-agent-jobs`
dataset). Kaggle is checked every 15 s (every minute after 30 min).

## One-time setup

**1. Claude:** `ant auth login`, or set `ANTHROPIC_API_KEY` (`setx ANTHROPIC_API_KEY sk-ant-...`).
Plan = 1 call per product; quality check is manual (no AI call per clip).

**2. Kaggle (free GPU):** phone-verify your account, then log in once: `kaggle auth login`
(or save an API token from kaggle.com → Settings → API). The sidebar shows whether the CLI is logged in and as whom
(*Check again* re-tests with one read-only call) and fills in the Kaggle username by itself. A 401/403/429 from Kaggle
comes with a one-line fix in the Activity log; a 429 is retried twice with backoff, never in a tight loop.
After the first push, open the notebook on kaggle.com once and check Settings shows **GPU** and **Internet on**.

**Weekly GPU quota, handled for you** (`config.json`):
- `quota_hours` (30), `quota_reset_day` (`sat`), `quota_reset_hour_utc` (0): the agent counts the GPU hours its own
  runs used since the last reset. Check these against kaggle.com → Settings → Quotas and fix them if Kaggle differs.
- Each run is sized to the hours left (first run: `first_run_clips`, 5, which also measures clips/hour), and the
  notebook stops starting clips before the quota runs out.
- If Kaggle refuses or stops a run for quota, rendering **pauses until the reset** and then continues by itself;
  planning and posting keep working. *Resume now* in the sidebar (or `dropship-agent resume`) clears a pause early.
- `gpu_auto` (true): renders on both T4 GPUs in fp16 (one GPU for a single clip); out-of-memory steps it back to
  1 GPU and the next clean run tries 2 again. Set `false` to always use 1 GPU.
- One Kaggle account only: Kaggle's rules allow one account per person, so the agent does not rotate accounts.

**3. Instagram — easiest: log in from the web UI.** Each account must be a Business account linked to a
Facebook Page you manage. Create a Meta app (developers.facebook.com → type *Business*), add **Facebook Login**,
set the redirect URI to `http://localhost:8765/auth/callback`, then in the UI sidebar open *Meta app setup*,
paste the App ID + secret and click **Connect Instagram accounts**. Tick every account in Facebook's dialog.
Tokens go to `secrets.json` (never sent to the browser; keep that file private). Pick the account per product
from the dropdown. While the app is in development mode only people with a role on the app can log in, which is
fine for your own accounts.
Each account in the sidebar shows its picture and a health line (checked when the UI starts, after connecting, and
with **Test connection**, which only reads: profile, Instagram's 24 h publishing limit, token permissions and expiry).
"Reconnect" appears when the login expired, a permission is missing, or access ends within 14 days.

**Ban protection (automatic, official API only):** before each post the agent checks, and skips to a later run when
needed: a per-account pause (set after a rate-limit error for 1 h, a 24 h-publishing-limit error for 6 h, an
Instagram action block for 24 h, an expired login until you reconnect); `max_posts_per_day` over every product using
the account (rolling 24 h, default 3); Instagram's own `content_publishing_limit`; Meta's API-usage headers (≥ 90 %
waits an hour); and the account's last 5 posts, so a caption already on Instagram is marked posted, never reposted.
Scheduled posts go out 0-10 random minutes after the run starts. Publish calls are never retried automatically
(only read calls are, with backoff), and tokens are stripped from every error before it is logged.

**3b. Alternative without the UI (system-user token):** for each product account:
- switch it to a **Business** account and link it to a **Facebook Page** (one Page per account);
- in business.facebook.com add all Pages + IG accounts to one Business portfolio;
- developers.facebook.com → create an app (type *Business*) → add *Instagram* (Facebook Login for Business);
- Business settings → *System users* → add one → assign the app + every Page/IG account → *Generate token* with
  `instagram_basic, instagram_content_publish, pages_show_list, pages_read_engagement, business_management`.
  A system-user token does not expire and covers every account: `setx IG_TOKEN <token>`.
- get each account's IG user id: `https://graph.facebook.com/v27.0/me/accounts?fields=name,instagram_business_account&access_token=<token>`

`products/<product>/account.json`:
```json
{ "ig_user_id": "17841400000000000", "token_env": "IG_TOKEN",
  "post_times": ["12:00", "19:00"], "caption_suffix": "\n\nAI-generated video", "max_posts_per_day": 3 }
```
`token_env` lets one account use a different token. Meta's API limit is per account per 24 h (the agent reads the live
number); `max_posts_per_day` (default 3, max 25) is the agent's own, much lower cap.

**4. Schedule posting (hourly):**
```
schtasks /create /tn dropship-post /sc hourly /tr "C:\Users\ninorz\dropship-agent\dropship-agent.exe post"
```
(The PC must be on; a missed slot is caught up next hour, one post per account per run.)

To render planned clips automatically (and resume after a quota pause), also schedule render every 3 hours.
It exits at once when nothing is planned, a pause is active, or another render is running:
```
schtasks /create /tn dropship-render /sc hourly /mo 3 /tr "C:\Users\ninorz\dropship-agent\dropship-agent.exe render"
```

## Checks
`go test ./...` — offline, no keys, nothing posted: settings patch (incl. `JOBS_INLINE` read back by Python), photo
padding, Reel edit, manual review collect, posting slots, quota and
GPU mode, the OpenAI-compatible request, and the web UI routes on a temp copy (upload, path safety, approve + re-edit,
background task, Instagram login, AI key handling), Graph error classification + token redaction, the pre-post
checks (limits, pauses, duplicate caption, daily cap), backoff/jitter bounds and the Kaggle error hints.

## Not verified yet (first real run = smoke test)
- the patched notebook on a live Kaggle GPU (graph is checked against ComfyUI's `LTXVImgToVideo` inputs, not run);
- the text `kaggle kernels status` prints (parsed by keyword; adjust `kernelStatus` if it never matches);
- Instagram resumable upload with your app (written from Meta's docs; test with one account first).
