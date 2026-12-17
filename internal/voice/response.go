package voice

import (
	"context"
	"strings"
	"time"

	"github.com/assistant-core/character-server/internal/deepseek"
	"github.com/assistant-core/character-server/internal/xai"
)

// replyTimeout bounds one reply, from the model request to the last audio.
const replyTimeout = 2 * time.Minute

// reply is one response, from response.created to response.completed. Only the
// session's loop touches it.
type reply struct {
	id      string
	cancel  context.CancelFunc
	started bool // output_audio.started was sent
	spoken  []spokenSentence
	text    strings.Builder
	timing  timing
}

// spokenSentence remembers when the client starts playing a sentence, so that
// an interrupted reply is remembered only as far as it was heard.
type spokenSentence struct {
	text    string
	playsAt time.Time
}

func (r *reply) heard(now time.Time) string {
	var heard []string
	for _, sentence := range r.spoken {
		if sentence.playsAt.Before(now) {
			heard = append(heard, sentence.text)
		}
	}
	return strings.Join(heard, " ")
}

// replyEvent is one step of a reply, sent to the session's loop. Exactly one
// field group is set.
type replyEvent struct {
	id       string
	emotion  string
	emoji    string
	delta    string
	sentence *sentence // its first audio follows
	asked    time.Time // with sentence: when its synthesis was requested
	audio    []byte
	done     bool
	status   string // with done
	err      error  // with done
}

type sentence struct {
	spoken  string
	display string
}

// speaker produces replies: model text, cut into sentences, spoken in order
// while the model is still writing.
type speaker struct {
	chat *deepseek.Client
	tts  *xai.TTS
	// emit hands an event to the session. Once ctx is canceled it fails,
	// except for the final one.
	emit func(context.Context, replyEvent) error
}

// say speaks fixed text, such as the greeting.
func (s *speaker) say(ctx context.Context, id, text string) {
	s.run(ctx, id, func(_ context.Context, onText func(string) error) (bool, error) {
		return false, onText(text)
	})
}

// answer speaks the model's reply to messages.
func (s *speaker) answer(ctx context.Context, id string, messages []deepseek.Message) {
	s.run(ctx, id, func(ctx context.Context, onText func(string) error) (bool, error) {
		return s.chat.Stream(ctx, messages, onText)
	})
}

type textSource func(ctx context.Context, onText func(string) error) (truncated bool, err error)

func (s *speaker) run(ctx context.Context, id string, source textSource) {
	sentences := make(chan sentence, 32)
	writing, stopWriting := context.WithCancel(ctx)
	defer stopWriting()
	var truncated bool
	var sourceErr error
	go func() {
		defer close(sentences)
		truncated, sourceErr = s.write(writing, id, source, sentences)
	}()

	speechErr := s.speak(ctx, id, sentences)
	if speechErr != nil {
		stopWriting()
		for range sentences { // Until the writer is done.
		}
	}
	err := speechErr
	if err == nil {
		err = sourceErr
	}
	status := statusCompleted
	switch {
	case err != nil:
		status = statusFailed
	case truncated:
		status = statusIncomplete
	}
	_ = s.emit(ctx, replyEvent{id: id, done: true, status: status, err: err})
}

// write streams text to the client and whole sentences to the voice.
func (s *speaker) write(ctx context.Context, id string, source textSource, out chan<- sentence) (bool, error) {
	var splitter sentenceSplitter
	send := func(text string) error {
		spoken := speakable(text)
		if spoken == "" {
			return nil
		}
		select {
		case out <- sentence{spoken: spoken, display: text}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	opening, opened := "", false
	truncated, err := source(ctx, func(delta string) error {
		if !opened {
			// The emotion goes out before anything else of the reply.
			opening += delta
			emotion, emoji, ready := leadingEmotion(opening)
			if !ready {
				return nil
			}
			opened, delta = true, opening
			if emotion != "" {
				if err := s.emit(ctx, replyEvent{id: id, emotion: emotion, emoji: emoji}); err != nil {
					return err
				}
			}
		}
		if err := s.emit(ctx, replyEvent{id: id, delta: delta}); err != nil {
			return err
		}
		for _, piece := range splitter.push(delta) {
			if err := send(piece); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return truncated, send(splitter.flush())
}

func (s *speaker) speak(ctx context.Context, id string, sentences <-chan sentence) error {
	for next := range sentences {
		first, asked := true, time.Now()
		err := s.tts.Speak(ctx, next.spoken, func(pcm []byte) error {
			if first {
				first = false
				if err := s.emit(ctx, replyEvent{id: id, sentence: &next, asked: asked}); err != nil {
					return err
				}
			}
			return s.emit(ctx, replyEvent{id: id, audio: pcm})
		})
		if err != nil {
			return err
		}
	}
	return nil
}
