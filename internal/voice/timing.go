package voice

import "time"

// timing collects the moments behind response.metrics.
type timing struct {
	speechEnd, committed, transcribed, firstText, speechAsked, firstAudio time.Time
}

// mark keeps the first time something happens.
func mark(at *time.Time, now time.Time) {
	if at.IsZero() {
		*at = now
	}
}

// event builds response.metrics, leaving out stages that did not happen.
func (t timing) event(responseID string) Event {
	event := Event{"type": "response.metrics", "response_id": responseID}
	for name, span := range map[string][2]time.Time{
		"end_of_utterance_ms": {t.speechEnd, t.committed},
		"transcription_ms":    {t.committed, t.transcribed},
		"llm_ttft_ms":         {t.transcribed, t.firstText},
		"tts_ttfb_ms":         {t.speechAsked, t.firstAudio},
		"e2e_latency_ms":      {t.speechEnd, t.firstAudio},
	} {
		if !span[0].IsZero() && !span[1].IsZero() {
			// A stage that ran ahead, during the silence, took no time.
			event[name] = max(0, span[1].Sub(span[0]).Milliseconds())
		}
	}
	return event
}
