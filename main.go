// fishlab: a tiny local playground for Fish Audio voice design + TTS.
//
//	FISH_API_KEY=... go run .        -> http://localhost:8787
//
// Everything is stdlib. State lives in ./data (voices, candidates, audio takes).
package main

import (
	"bytes"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

const apiBase = "https://api.fish.audio"

var (
	_       = loadDotEnv(".env") // must run before the vars below read the environment
	apiKey  = os.Getenv("FISH_API_KEY")
	dataDir = envOr("FISH_LAB_DATA", "data")
	client  = &http.Client{Timeout: 3 * time.Minute}
	mu      sync.Mutex // guards the json state files
)

// loadDotEnv reads KEY=VALUE lines from path. Real environment variables win.
func loadDotEnv(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return nil
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// ---------- persisted state ----------

type Candidate struct {
	ID        string `json:"id"`
	Instr     string `json:"instruction"`
	Text      string `json:"text"`
	Signature string `json:"signature"`
	AudioURL  string `json:"audio_url"`
	DurMS     int    `json:"duration_ms"`
	Created   string `json:"created"`
}

type Voice struct {
	ID          string `json:"id"` // Fish model _id, usable as reference_id
	Title       string `json:"title"`
	Instruction string `json:"instruction"`
	Created     string `json:"created"`
}

type store struct {
	Candidates map[string]Candidate `json:"candidates"`
	Voices     []Voice              `json:"voices"`
}

func loadStore() store {
	s := store{Candidates: map[string]Candidate{}}
	b, err := os.ReadFile(filepath.Join(dataDir, "state.json"))
	if err == nil {
		_ = json.Unmarshal(b, &s)
	}
	if s.Candidates == nil {
		s.Candidates = map[string]Candidate{}
	}
	return s
}

func saveStore(s store) {
	b, _ := json.MarshalIndent(s, "", "  ")
	_ = os.WriteFile(filepath.Join(dataDir, "state.json"), b, 0o644)
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, format string, a ...any) {
	writeJSON(w, code, map[string]string{"error": fmt.Sprintf(format, a...)})
}

func fishDo(req *http.Request) ([]byte, int, error) {
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return b, resp.StatusCode, err
}

func upstreamErr(w http.ResponseWriter, body []byte, status int) {
	fail(w, 502, "fish api %d: %s", status, strings.TrimSpace(string(body)))
}

func needKey(w http.ResponseWriter) bool {
	if apiKey == "" {
		fail(w, 500, "FISH_API_KEY is not set; restart the server with it exported")
		return false
	}
	return true
}

// ---------- handlers ----------

// POST /api/design {instruction, text, language, n, seed}
func handleDesign(w http.ResponseWriter, r *http.Request) {
	if !needKey(w) {
		return
	}
	var in struct {
		Instruction string `json:"instruction"`
		Text        string `json:"text"` // preview line, max 150 chars
		Language    string `json:"language"`
		N           int    `json:"n"`
		Seed        *int   `json:"seed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Instruction) == "" {
		fail(w, 400, "instruction is required")
		return
	}
	body := map[string]any{"instruction": in.Instruction}
	if in.Text != "" {
		body["reference_text"] = truncRunes(in.Text, 150)
	}
	if in.Language != "" {
		body["language"] = in.Language
	}
	if in.N > 0 {
		body["n"] = in.N
	}
	if in.Seed != nil {
		body["seed"] = *in.Seed
	}
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", apiBase+"/v1/voice-design", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("model", "voice-design-1")
	raw, status, err := fishDo(req)
	if err != nil {
		fail(w, 502, "%v", err)
		return
	}
	if status != 200 {
		upstreamErr(w, raw, status)
		return
	}
	var resp struct {
		Candidates []struct {
			ID          string `json:"id"`
			Index       int    `json:"index"`
			AudioBase64 string `json:"audio_base64"`
			DurationMS  int    `json:"duration_ms"`
			Text        string `json:"text"`
			Signature   string `json:"signature"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		fail(w, 502, "bad response: %v", err)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	st := loadStore()
	var out []Candidate
	for _, c := range resp.Candidates {
		audio, err := base64.StdEncoding.DecodeString(c.AudioBase64)
		if err != nil {
			continue
		}
		name := "cand_" + safeID(c.ID) + ".wav"
		_ = os.WriteFile(filepath.Join(dataDir, "audio", name), audio, 0o644)
		cand := Candidate{ID: c.ID, Instr: in.Instruction, Text: c.Text, Signature: c.Signature,
			AudioURL: "/audio/" + name, DurMS: c.DurationMS, Created: time.Now().Format(time.RFC3339)}
		st.Candidates[c.ID] = cand
		out = append(out, cand)
	}
	saveStore(st)
	writeJSON(w, 200, map[string]any{"candidates": out})
}

// POST /api/voices {candidate_id, title} -> saves candidate as a reusable Fish voice
func handleCreateVoice(w http.ResponseWriter, r *http.Request) {
	if !needKey(w) {
		return
	}
	var in struct {
		CandidateID string `json:"candidate_id"`
		Title       string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.CandidateID == "" {
		fail(w, 400, "candidate_id is required")
		return
	}
	if in.Title == "" {
		in.Title = "fishlab voice " + time.Now().Format("01-02 15:04")
	}
	mu.Lock()
	st := loadStore()
	cand, ok := st.Candidates[in.CandidateID]
	mu.Unlock()
	if !ok {
		fail(w, 404, "unknown candidate")
		return
	}
	audio, err := os.ReadFile(filepath.Join(dataDir, "audio", filepath.Base(cand.AudioURL)))
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("type", "tts")
	_ = mw.WriteField("title", in.Title)
	_ = mw.WriteField("train_mode", "fast")
	_ = mw.WriteField("visibility", "private")
	if cand.Text != "" {
		_ = mw.WriteField("texts", cand.Text)
	}
	if cand.Signature != "" {
		_ = mw.WriteField("voice_design_signatures", cand.Signature)
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="voices"; filename="voice.wav"`)
	h.Set("Content-Type", "audio/wav")
	fw, _ := mw.CreatePart(h)
	_, _ = fw.Write(audio)
	_ = mw.Close()

	req, _ := http.NewRequest("POST", apiBase+"/model", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	raw, status, err := fishDo(req)
	if err != nil {
		fail(w, 502, "%v", err)
		return
	}
	if status != 200 && status != 201 {
		upstreamErr(w, raw, status)
		return
	}
	var m struct {
		ID string `json:"_id"`
	}
	_ = json.Unmarshal(raw, &m)
	if m.ID == "" {
		fail(w, 502, "no _id in response: %s", raw)
		return
	}
	v := Voice{ID: m.ID, Title: in.Title, Instruction: cand.Instr, Created: time.Now().Format(time.RFC3339)}
	mu.Lock()
	st = loadStore()
	st.Voices = append([]Voice{v}, st.Voices...)
	saveStore(st)
	mu.Unlock()
	writeJSON(w, 200, v)
}

// GET /api/candidates: every designed candidate ever generated, newest first.
func handleListCandidates(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	st := loadStore()
	mu.Unlock()
	out := make([]Candidate, 0, len(st.Candidates))
	for _, c := range st.Candidates {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created > out[j].Created })
	writeJSON(w, 200, out)
}

// GET/PUT /api/script: the whole script document (lines, takes, active voice, settings).
// Stored verbatim as data/script.json so every tab/browser/agent sees the same thing.
func handleGetScript(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	b, err := os.ReadFile(filepath.Join(dataDir, "script.json"))
	if err != nil {
		b = []byte("{}")
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func handlePutScript(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil || !json.Valid(b) {
		fail(w, 400, "invalid json")
		return
	}
	mu.Lock()
	defer mu.Unlock()
	p := filepath.Join(dataDir, "script.json")
	if err := os.WriteFile(p+".tmp", b, 0o644); err == nil {
		err = os.Rename(p+".tmp", p)
	}
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// POST /api/clone (multipart: title, text?, enhance?, voices=<audio file(s)>)
// Instant voice cloning: uploads reference audio to Fish /model and stores the resulting voice.
func handleClone(w http.ResponseWriter, r *http.Request) {
	if !needKey(w) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 60<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		fail(w, 400, "bad upload: %v", err)
		return
	}
	files := r.MultipartForm.File["voices"]
	if len(files) == 0 {
		fail(w, 400, "attach at least one audio file")
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		title = "clone " + time.Now().Format("01-02 15:04")
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("type", "tts")
	_ = mw.WriteField("title", title)
	_ = mw.WriteField("train_mode", "fast")
	_ = mw.WriteField("visibility", "private")
	if e := r.FormValue("enhance"); e == "true" || e == "false" {
		_ = mw.WriteField("enhance_audio_quality", e)
	}
	if t := strings.TrimSpace(r.FormValue("text")); t != "" {
		_ = mw.WriteField("texts", t) // transcript of the (single) sample; improves similarity
	}
	var names []string
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			fail(w, 400, "%v", err)
			return
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="voices"; filename=%q`, filepath.Base(fh.Filename)))
		if ct := fh.Header.Get("Content-Type"); ct != "" {
			h.Set("Content-Type", ct)
		}
		fw, _ := mw.CreatePart(h)
		_, _ = io.Copy(fw, f)
		f.Close()
		names = append(names, filepath.Base(fh.Filename))
	}
	_ = mw.Close()
	req, _ := http.NewRequest("POST", apiBase+"/model", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	raw, status, err := fishDo(req)
	if err != nil {
		fail(w, 502, "%v", err)
		return
	}
	if status != 200 && status != 201 {
		upstreamErr(w, raw, status)
		return
	}
	var m struct {
		ID string `json:"_id"`
	}
	_ = json.Unmarshal(raw, &m)
	if m.ID == "" {
		fail(w, 502, "no _id in response: %s", raw)
		return
	}
	v := Voice{ID: m.ID, Title: title, Instruction: "cloned from " + strings.Join(names, ", "), Created: time.Now().Format(time.RFC3339)}
	mu.Lock()
	st := loadStore()
	st.Voices = append([]Voice{v}, st.Voices...)
	saveStore(st)
	mu.Unlock()
	writeJSON(w, 200, v)
}

func handleListVoices(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	st := loadStore()
	if st.Voices == nil {
		st.Voices = []Voice{}
	}
	writeJSON(w, 200, st.Voices)
}

// POST /api/voices/add {id, title}: register an existing Fish voice id (e.g. from the Fish library)
func handleAddVoice(w http.ResponseWriter, r *http.Request) {
	var in Voice
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ID == "" {
		fail(w, 400, "id is required")
		return
	}
	if in.Title == "" {
		in.Title = in.ID
	}
	in.Created = time.Now().Format(time.RFC3339)
	mu.Lock()
	st := loadStore()
	st.Voices = append([]Voice{in}, st.Voices...)
	saveStore(st)
	mu.Unlock()
	writeJSON(w, 200, in)
}

// POST /api/tts {text, voice_id, model: "draft"|"final", format, speed, ...}
// Returns JSON with a URL to the saved take so both humans and agents can fetch it.
func handleTTS(w http.ResponseWriter, r *http.Request) {
	if !needKey(w) {
		return
	}
	var in struct {
		Text        string   `json:"text"`
		VoiceID     string   `json:"voice_id"`
		Mode        string   `json:"mode"` // draft | final
		Format      string   `json:"format"`
		Speed       *float64 `json:"speed"`
		Language    string   `json:"language"`
		Normalize   *bool    `json:"normalize"`
		Latency     string   `json:"latency"`
		ConfirmCost bool     `json:"confirm_cost"` // must be true for final
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Text) == "" {
		fail(w, 400, "text is required")
		return
	}
	model := "s3-pro-free"
	if in.Mode == "final" {
		if !in.ConfirmCost {
			fail(w, 400, "final render uses paid s3-pro; send confirm_cost=true")
			return
		}
		model = "s3-pro"
	}
	if in.Format == "" {
		in.Format = "mp3"
	}
	body := map[string]any{"text": in.Text, "format": in.Format}
	if in.VoiceID != "" {
		body["reference_id"] = in.VoiceID
	}
	if in.Speed != nil && *in.Speed != 1 {
		body["prosody"] = map[string]any{"speed": *in.Speed}
	}
	if in.Language != "" {
		body["language"] = in.Language
	}
	if in.Normalize != nil {
		body["normalize"] = *in.Normalize
	}
	if in.Latency != "" {
		body["latency"] = in.Latency
	}
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", apiBase+"/v1/tts", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("model", model)
	t0 := time.Now()
	raw, status, err := fishDo(req)
	if err != nil {
		fail(w, 502, "%v", err)
		return
	}
	if status != 200 {
		upstreamErr(w, raw, status)
		return
	}
	name := fmt.Sprintf("take_%s_%s.%s", time.Now().Format("20060102-150405.000"), model, in.Format)
	name = strings.ReplaceAll(name, ".000", "")
	if err := os.WriteFile(filepath.Join(dataDir, "audio", name), raw, 0o644); err != nil {
		fail(w, 500, "%v", err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"url": "/audio/" + name, "model": model, "bytes": len(raw),
		"elapsed_ms": time.Since(t0).Milliseconds(), "utf8_bytes": len(in.Text),
		"est_cost_usd": estCost(model, len(in.Text)),
	})
}

func estCost(model string, utf8Bytes int) float64 {
	if model == "s3-pro" {
		return float64(utf8Bytes) * 15.0 / 1e6
	}
	return 0
}

func safeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func main() {
	if err := os.MkdirAll(filepath.Join(dataDir, "audio"), 0o755); err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/design", handleDesign)
	mux.HandleFunc("POST /api/voices", handleCreateVoice)
	mux.HandleFunc("POST /api/clone", handleClone)
	mux.HandleFunc("POST /api/voices/add", handleAddVoice)
	mux.HandleFunc("GET /api/voices", handleListVoices)
	mux.HandleFunc("GET /api/candidates", handleListCandidates)
	mux.HandleFunc("GET /api/script", handleGetScript)
	mux.HandleFunc("PUT /api/script", handlePutScript)
	mux.HandleFunc("POST /api/tts", handleTTS)
	mux.Handle("GET /audio/", http.StripPrefix("/audio/", http.FileServer(http.Dir(filepath.Join(dataDir, "audio")))))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := webFS.ReadFile("web/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
	addr := envOr("ADDR", "127.0.0.1:8787")
	if apiKey == "" {
		log.Println("WARNING: FISH_API_KEY not set; API calls will fail")
	}
	log.Printf("fishlab listening on http://%s (data in ./%s)", addr, dataDir)
	log.Fatal(http.ListenAndServe(addr, mux))
}
