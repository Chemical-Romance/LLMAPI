package upstream

import "testing"

func TestParseAudioUsage(t *testing.T) {
	body := []byte(`{
		"id": "abc",
		"model": "doubao-seed-audio-1-5-261128",
		"content": {"audios": [{"url": "https://example.com/a.wav"}]},
		"output_format": "wav",
		"usage": {"duration_ms": 5000, "final_duration_ms": 4800}
	}`)
	u := ParseAudioUsage(body)
	if u.Audios != 1 {
		t.Fatalf("Audios = %d, want 1", u.Audios)
	}
	if u.DurationMs != 5000 || u.FinalDurationMs != 4800 {
		t.Fatalf("durations = %d/%d, want 5000/4800", u.DurationMs, u.FinalDurationMs)
	}
	if got := u.BillableDurationMs(); got != 4800 {
		t.Fatalf("BillableDurationMs = %d, want 4800", got)
	}
	fallback := AudioUsage{DurationMs: 3000}
	if got := fallback.BillableDurationMs(); got != 3000 {
		t.Fatalf("BillableDurationMs fallback = %d, want 3000", got)
	}
}

func TestParseAudioUsageInvalid(t *testing.T) {
	u := ParseAudioUsage([]byte("not json"))
	if u.Audios != 0 || u.DurationMs != 0 || u.FinalDurationMs != 0 {
		t.Fatalf("expected zero usage, got %+v", u)
	}
}
