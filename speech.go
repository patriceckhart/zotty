package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Local text to speech for the igor watch app with Piper. The answer
// language picks the voice: a German male voice for German, an English
// male voice otherwise. Audio is returned as AAC (m4a), which watchOS
// plays natively and which is much smaller than WAV.
//
//	POST /agent/speech {text} -> audio/mp4
//
// Setup (once): piper on PATH or in ~/.local/bin and the voice models in
// ~/.igor-voice/voices:
//
//	de_DE-thorsten-high.onnx(.json)
//	en_US-ryan-high.onnx(.json)

type SpeechConfig struct {
	Piper  string
	Voices string
	Cache  string
	German string
	Other  string
}

func defaultSpeech() SpeechConfig {
	h, _ := os.UserHomeDir()
	piper, err := exec.LookPath("piper")
	if err != nil {
		piper = filepath.Join(h, ".local", "bin", "piper")
	}
	base := filepath.Join(h, ".igor-voice")
	return SpeechConfig{
		Piper:  piper,
		Voices: filepath.Join(base, "voices"),
		Cache:  filepath.Join(base, "cache"),
		German: "de_DE-thorsten-high",
		Other:  "en_US-ryan-high",
	}
}

const maxSpeech = 4000

var (
	codeBlock = regexp.MustCompile("(?s)```.*?(```|$)")
	mdLink    = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	mdMarks   = regexp.MustCompile("[`*_#>|]")
	wordRe    = regexp.MustCompile(`[\p{L}']+`)
)

// speakable strips code and markdown, which read badly aloud.
func speakable(md string) string {
	s := codeBlock.ReplaceAllString(md, "")
	s = mdLink.ReplaceAllString(s, "$1")
	s = mdMarks.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxSpeech {
		s = string(r[:maxSpeech])
	}
	return s
}

var (
	germanWords  = set("der die das und ist nicht ich du sie wir ein eine einen mit auf für von zu den dem im ist sind war habe hat wird werden auch noch schon aber oder wenn dass kann jetzt hier mir dir es")
	englishWords = set("the and is are not i you we a an with on for of to in it this that was have has will be also already but or if can now here me my your")
)

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

// isGerman guesses the language from common function words and umlauts.
func isGerman(text string) bool {
	de, en := 0, 0
	for _, w := range wordRe.FindAllString(strings.ToLower(text), 400) {
		if germanWords[w] {
			de++
		}
		if englishWords[w] {
			en++
		}
	}
	if strings.ContainsAny(text, "äöüÄÖÜß") {
		de += 2
	}
	return de > en
}

func (c SpeechConfig) voiceFor(text string) string {
	if isGerman(text) {
		return c.German
	}
	return c.Other
}

func (c SpeechConfig) synthesize(ctx context.Context, text string) ([]byte, string, error) {
	voice := c.voiceFor(text)
	model := filepath.Join(c.Voices, voice+".onnx")
	if _, err := os.Stat(model); err != nil {
		return nil, voice, errors.New("voice model missing: " + model)
	}
	sum := sha256.Sum256([]byte(voice + "\x00" + text))
	key := hex.EncodeToString(sum[:16])
	cached := filepath.Join(c.Cache, key+".m4a")
	if b, err := os.ReadFile(cached); err == nil {
		return b, voice, nil
	}
	if err := os.MkdirAll(c.Cache, 0o700); err != nil {
		return nil, voice, err
	}
	wav := filepath.Join(c.Cache, key+".wav")
	defer os.Remove(wav)
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Piper, "-m", model, "-f", wav)
	cmd.Stdin = strings.NewReader(text)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return nil, voice, errors.New("piper: " + truncate(strings.TrimSpace(errb.String()), 200))
	}
	// afconvert ships with macOS.
	tmp := cached + ".tmp"
	if out, err := exec.CommandContext(ctx, "afconvert", "-f", "m4af", "-d", "aac", "-b", "48000", wav, tmp).CombinedOutput(); err != nil {
		return nil, voice, errors.New("afconvert: " + truncate(strings.TrimSpace(string(out)), 200))
	}
	if err := os.Rename(tmp, cached); err != nil {
		return nil, voice, err
	}
	pruneCache(c.Cache, 200)
	b, err := os.ReadFile(cached)
	return b, voice, err
}

// pruneCache keeps the newest n files.
func pruneCache(dir string, n int) {
	des, err := os.ReadDir(dir)
	if err != nil || len(des) <= n {
		return
	}
	type f struct {
		path string
		mod  time.Time
	}
	var files []f
	for _, de := range des {
		if info, err := de.Info(); err == nil {
			files = append(files, f{filepath.Join(dir, de.Name()), info.ModTime()})
		}
	}
	for i := 1; i < len(files); i++ {
		for j := i; j > 0 && files[j].mod.After(files[j-1].mod); j-- {
			files[j], files[j-1] = files[j-1], files[j]
		}
	}
	for _, x := range files[n:] {
		os.Remove(x.path)
	}
}

func (s *Server) serveSpeech(w http.ResponseWriter, r *http.Request) {
	if !s.agentAuthorized(w, r, http.MethodPost) {
		return
	}
	var p struct {
		Text string `json:"text"`
	}
	if err := readBody(r, &p); err != nil {
		http.Error(w, "text required", http.StatusBadRequest)
		return
	}
	text := speakable(p.Text)
	if text == "" {
		http.Error(w, "nothing to say", http.StatusBadRequest)
		return
	}
	audio, voice, err := s.Speech.synthesize(r.Context(), text)
	if err != nil {
		http.Error(w, truncate(err.Error(), 300), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "audio/mp4")
	w.Header().Set("X-Voice", voice)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(audio)
}
