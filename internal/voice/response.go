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

// draft is a reply prepared while the user may still go on. Nothing of it
// reaches the client before the turn ends.
type draft struct {
	reply *reply
	text  string // what it answers
	held  []replyEvent
}

// replyEvent is one step of a reply, sent to the session's loop. Exactly one
// field group is set.
type replyEvent struct {
	id       string
	at       time.Time
	emotion  string
	emoji    string
	delta    string
	sentence *sentence // its first audio follows
	asked    time.Time // with sentence: when its text began to go out
	audio    []byte
	done     bool
	status   string // with done
	err      error  // with done
}

type sentence struct {
	index   int
	spoken  string
	display string
	asked   time.Time
}

// speaker produces replies. Every piece of text goes to the voice as soon as
// the model writes it; sentences only mark where captions change.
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
	parts := make(chan xai.TextPart, 64)
	sentences := make(chan sentence, 64)
	writing, stopWriting := context.WithCancel(ctx)
	defer stopWriting()
	written := make(chan struct{})
	var truncated bool
	var sourceErr error
	go func() {
		defer close(written)
		defer close(parts)
		truncated, sourceErr = s.write(writing, id, source, parts, sentences)
	}()

	next := sentence{index: -1}
	speechErr := s.tts.Stream(ctx, parts, func(index int, pcm []byte) error {
		for next.index < index { // A sentence is queued before its text ends.
			next = <-sentences
			if next.index == index {
				if err := s.emit(ctx, replyEvent{id: id, sentence: &next, asked: next.asked}); err != nil {
					return err
				}
			}
		}
		return s.emit(ctx, replyEvent{id: id, audio: pcm})
	})
	stopWriting()
	<-written
	err := speechErr
	if err == nil {
		err = sourceErr // Set before the parts ended, so never by stopWriting.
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

// write streams text to the client and to the voice.
func (s *speaker) write(ctx context.Context, id string, source textSource, parts chan<- xai.TextPart, sentences chan<- sentence) (bool, error) {
	var splitter sentenceSplitter
	current := sentence{}
	sent := 0 // bytes of the current sentence, filtered, given to the voice
	give := func(text string, end bool) error {
		part := xai.TextPart{End: end}
		if filtered := filter(text); len(filtered) > sent {
			part.Text = filtered[sent:]
			sent = len(filtered)
		}
		if part.Text == "" && !end {
			return nil
		}
		if current.asked.IsZero() {
			current.asked = time.Now()
		}
		if end {
			current.spoken, current.display = speakable(text), text
			select {
			case sentences <- current:
			case <-ctx.Done():
				return ctx.Err()
			}
			current, sent = sentence{index: current.index + 1}, 0
		}
		select {
		case parts <- part:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	speak := func(text string, end bool) error {
		if speakable(text) == "" {
			return nil // No word yet, or none at all.
		}
		return give(text, end)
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
			if err := speak(piece, true); err != nil {
				return err
			}
		}
		return speak(splitter.unfinished(), false)
	})
	if err != nil {
		return false, err
	}
	return truncated, speak(splitter.flush(), true)
}
