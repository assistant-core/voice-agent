package voice

import (
	"context"
	"time"

	"github.com/assistant-core/character-server/internal/xai"
)

const (
	sttAttempts = 4
	sttBackoff  = 250 * time.Millisecond
	// A stream that lived this long was healthy: forget earlier failures.
	sttHealthy = 30 * time.Second
)

// listener streams the microphone to speech recognition and reconnects when
// the stream drops. Audio waits in the queue while it connects.
type listener struct {
	client   xai.Client
	language string
	in       chan heardAudio
	out      chan xai.Transcript
}

// heardAudio is audio to send or, when empty, a request to finalize.
type heardAudio []byte

func newListener(client xai.Client, language string) *listener {
	return &listener{
		client: client, language: language,
		in:  make(chan heardAudio, 1500), // a minute of 40 ms frames
		out: make(chan xai.Transcript, 8),
	}
}

// run returns when ctx ends or the service stays unreachable.
func (l *listener) run(ctx context.Context) error {
	var samples int64 // taken from the queue so far
	for attempt := 1; ; attempt++ {
		opened := time.Now()
		stt, err := l.client.DialSTT(ctx, l.language)
		if err == nil {
			err = l.stream(ctx, stt, &samples)
			stt.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(opened) > sttHealthy {
			attempt = 1
		}
		if attempt >= sttAttempts {
			return err
		}
		select {
		case <-time.After(sttBackoff << attempt):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (l *listener) stream(ctx context.Context, stt *xai.STT, samples *int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Each connection counts time from zero; report positions in the call.
	offset := float64(*samples) / InputRate
	failed := make(chan error, 1)
	go func() {
		for {
			transcript, err := stt.Next(ctx)
			if err != nil {
				failed <- err
				return
			}
			transcript.Start += offset
			transcript.End += offset
			for i := range transcript.Words {
				transcript.Words[i].Start += offset
				transcript.Words[i].End += offset
			}
			select {
			case l.out <- transcript:
			case <-ctx.Done():
				failed <- ctx.Err()
				return
			}
		}
	}()
	for {
		select {
		case audio := <-l.in:
			var err error
			if len(audio) == 0 {
				err = stt.Finalize(ctx)
			} else {
				*samples += int64(len(audio) / 2)
				err = stt.Send(ctx, audio)
			}
			if err != nil {
				return err
			}
		case err := <-failed:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
