# fishlab

Local playground for [Fish Audio](https://fish.audio): script drafts with the free `s3-pro-free` model, final renders with paid `s3-pro`, voice design, and voice cloning. Single Go binary, stdlib only, embedded web UI.

```
cp .env.example .env   # put FISH_API_KEY in it (or export it)
go run .               # http://127.0.0.1:8787
```

Settings (env or `.env`): `FISH_API_KEY`, `ADDR` (default `127.0.0.1:8787`), `FISH_LAB_DATA` (default `data`).
All state (voices, candidates, script, takes, audio) lives in `./data` and is shared across tabs/browsers.

## Tabs
- **Script & render** (`/#script`): lines with emotion tags (`[excited]`, `<emphasis>…</emphasis>`), free drafts, paid finals (confirm + cost estimate).
- **Voice cloning** (`/#clone`): upload your own audio sample -> private Fish voice. Only clone voices you have permission to use.
- **Voice design** (`/#design`): describe a voice, audition candidates, save one as a voice.

## JSON API (agent-friendly; UI elements also carry `data-testid` attributes)
- `POST /api/design` `{instruction, text?, language?, n?, seed?}` -> `{candidates:[{id,audio_url,signature,...}]}`
- `GET  /api/candidates`
- `POST /api/voices` `{candidate_id, title}` -> save a candidate as a voice
- `POST /api/clone` multipart `title, text?, enhance?, voices=<file>`
- `GET  /api/voices`, `POST /api/voices/add` `{id, title?}`
- `POST /api/tts` `{text, voice_id?, mode:"draft"|"final", format?, speed?, confirm_cost?}` -> `{url, model, elapsed_ms, est_cost_usd}`; final requires `confirm_cost:true`
- `GET/PUT /api/script`, `GET /audio/<file>`

No auth: it binds to localhost by default and spends your API credits. Don't expose it publicly.
