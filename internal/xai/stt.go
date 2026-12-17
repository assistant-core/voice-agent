package xai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/coder/websocket"
)

// Word is one transcribed word, in seconds from the start of the stream.
type Word struct {
	Text  string  `json:"text"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// Transcript is one finished utterance.
type Transcript struct {
	Text  string
	Words []Word
	// Start and End bound the audio it covers, in seconds from the start of
	// the stream.
	Start, End float64
}

// STT is one streaming transcription of 16 kHz mono PCM16.
type STT struct {
	conn *websocket.Conn
}

// DialSTT opens a stream and waits until it accepts audio.
func (c Client) DialSTT(ctx context.Context, language string) (*STT, error) {
	conn, err := c.dial(ctx, "/stt", url.Values{
		"model":       {"grok-voice-transcribe-2.0"},
		"sample_rate": {"16000"},
		"encoding":    {"pcm"},
		"language":    {language},
		// Write numbers and units the way people write them.
		"format": {"true"},
		// The caller decides where a turn ends and says so with Finalize, so
		// the service's own endpointing only acts as a backstop.
		"endpointing": {"5000"},
	})
	if err != nil {
		return nil, err
	}
	s := &STT{conn: conn}
	ready, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	for {
		event, err := s.read(ready)
		if err != nil {
			s.Close()
			return nil, err
		}
		if event.Type == "transcript.created" {
			return s, nil
		}
	}
}

// Send streams raw audio.
func (s *STT) Send(ctx context.Context, pcm []byte) error {
	return write(ctx, s.conn, websocket.MessageBinary, pcm)
}

// Finalize asks for the transcript of everything sent so far, now.
func (s *STT) Finalize(ctx context.Context) error {
	return write(ctx, s.conn, websocket.MessageText, []byte(`{"type":"finalize"}`))
}

// Next blocks until an utterance is final. Canceling ctx closes the stream.
func (s *STT) Next(ctx context.Context) (Transcript, error) {
	for {
		event, err := s.read(ctx)
		if err != nil {
			return Transcript{}, err
		}
		// Earlier chunks are skipped: the utterance's last event repeats
		// their text.
		if event.Type == "transcript.partial" && event.IsFinal && event.SpeechFinal {
			return Transcript{
				Text: event.Text, Words: event.Words,
				Start: event.Start, End: event.Start + event.Duration,
			}, nil
		}
	}
}

// Close drops the connection.
func (s *STT) Close() { s.conn.CloseNow() }

type sttEvent struct {
	Type        string  `json:"type"`
	Text        string  `json:"text"`
	Words       []Word  `json:"words"`
	IsFinal     bool    `json:"is_final"`
	SpeechFinal bool    `json:"speech_final"`
	Start       float64 `json:"start"`
	Duration    float64 `json:"duration"`
	Message     string  `json:"message"`
}

func (s *STT) read(ctx context.Context) (sttEvent, error) {
	_, data, err := s.conn.Read(ctx)
	if err != nil {
		return sttEvent{}, fmt.Errorf("xai stt: %w", err)
	}
	var event sttEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return sttEvent{}, fmt.Errorf("xai stt: %w", err)
	}
	if event.Type == "error" {
		return sttEvent{}, fmt.Errorf("xai stt: %s", event.Message)
	}
	return event, nil
}
