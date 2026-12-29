package api

import (
	"encoding/json"
	"testing"

	"llm-api/internal/domain"
	"llm-api/internal/upstream"
)

func TestBuildAudioRequestFromChat(t *testing.T) {
	body := []byte(`{"model":"llm-audio","messages":[{"role":"user","content":"你好"}],"max_tokens":16,"stream":true}`)
	out, meta, err := buildAudioRequest(body)
	if err != nil {
		t.Fatalf("buildAudioRequest: %v", err)
	}
	if meta.Model != "llm-audio" {
		t.Fatalf("meta.Model = %q", meta.Model)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("invalid output json: %v", err)
	}
	if m["output_format"] != "wav" {
		t.Fatalf("output_format = %v, want wav", m["output_format"])
	}
	if m["watermark"] != false {
		t.Fatalf("watermark = %v, want false", m["watermark"])
	}
	if _, ok := m["messages"]; ok {
		t.Fatalf("messages should be removed")
	}
	content, _ := m["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content len = %d, want 1", len(content))
	}
	part, _ := content[0].(map[string]any)
	if part["type"] != "text" || part["text"] != "你好" {
		t.Fatalf("content[0] = %v", part)
	}
}

func TestBuildAudioRequestPreservesAudioOptions(t *testing.T) {
	body := []byte(`{
		"model":"llm-audio",
		"content":[{"type":"text","text":"desc"}],
		"output_format":"mp3",
		"audio_config":{"sample_rate":24000},
		"watermark":true
	}`)
	out, _, err := buildAudioRequest(body)
	if err != nil {
		t.Fatalf("buildAudioRequest: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("invalid output json: %v", err)
	}
	if m["output_format"] != "mp3" || m["watermark"] != true {
		t.Fatalf("options not preserved: %v", m)
	}
	cfg, _ := m["audio_config"].(map[string]any)
	if cfg == nil || cfg["sample_rate"] != float64(24000) {
		t.Fatalf("audio_config = %v", m["audio_config"])
	}
}

func TestBuildAudioRequestMultipartMessages(t *testing.T) {
	body := []byte(`{"model":"llm-audio","messages":[{"role":"system","content":"sys"},{"role":"user","content":[{"type":"text","text":"第一段"},{"type":"image_url","image_url":{"url":"x"}},{"type":"text","text":"第二段"}]}]}`)
	out, _, err := buildAudioRequest(body)
	if err != nil {
		t.Fatalf("buildAudioRequest: %v", err)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	content := m["content"].([]any)
	part := content[0].(map[string]any)
	if part["text"] != "第一段\n第二段" {
		t.Fatalf("text = %q", part["text"])
	}
}

func TestBuildAudioRequestRequiresText(t *testing.T) {
	body := []byte(`{"model":"llm-audio","messages":[]}`)
	if _, _, err := buildAudioRequest(body); err == nil {
		t.Fatal("expected error for missing text")
	}
}

func TestAudioChargePerMinute(t *testing.T) {
	cases := []struct {
		durMs  int64
		mult   float64
		actual float64
	}{
		{1000, 1, 1.0 / 60},
		{30000, 1, 0.5},
		{60000, 1, 1},
		{3299400, 1, 54.99},
		{60000, 2, 2},
		{120000, 0.5, 1},
	}
	for _, c := range cases {
		actual, _ := audioCharge(domain.ModeToken, 0, c.mult, 99, upstream.AudioUsage{DurationMs: c.durMs, Audios: 1})
		if diff := actual - c.actual; diff > 1e-9 || diff < -1e-9 {
			t.Fatalf("dur=%dms mult=%v: got %v, want %v", c.durMs, c.mult, actual, c.actual)
		}
	}
	if actual, _ := audioCharge(domain.ModeToken, 0, 1, 5, upstream.AudioUsage{}); actual != 5 {
		t.Fatalf("missing duration should fall back to reservation, got %v", actual)
	}
	if actual, _ := audioCharge(domain.ModeCalls, 2, 1, 0, upstream.AudioUsage{Audios: 2}); actual != 4 {
		t.Fatalf("calls mode got %v, want 4", actual)
	}
}
