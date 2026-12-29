package route

import (
	"testing"

	"llm-api/internal/domain"
)

func TestReserveNeedAudioMinute(t *testing.T) {
	q := &domain.Quota{Mode: domain.ModeToken, Type: domain.ModelTypeSpeech, Multiplier: 1}
	if got := ReserveNeed(q, 0, 1, 2048); got != 1 {
		t.Fatalf("speech token reserve = %v, want 1 minute", got)
	}
	q.Multiplier = 2
	if got := ReserveNeed(q, 0, 1, 2048); got != 2 {
		t.Fatalf("speech token reserve with mult=2 = %v, want 2", got)
	}
	q.Multiplier = 0.5
	if got := ReserveNeed(q, 0, 1, 2048); got != 1 {
		t.Fatalf("speech token reserve with mult=0.5 = %v, want 1", got)
	}
}
