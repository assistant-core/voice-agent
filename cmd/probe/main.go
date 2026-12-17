// Command probe measures latency. By itself it times the three providers;
// with -server it holds a spoken conversation with a running server. Both use
// the keys in .env, make real requests and cost a few cents.
//
//	go run ./cmd/probe
//	go run ./cmd/probe -server http://localhost:8080
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/assistant-core/voice-agent/internal/config"
	"github.com/assistant-core/voice-agent/internal/deepseek"
	"github.com/assistant-core/voice-agent/internal/xai"
)

const (
	frameBytes = 1280 // 40 ms at 16 kHz, what the clients send
	frameTime  = 40 * time.Millisecond
	// The server asks for a transcript after this much silence.
	turnSilence = 160 * time.Millisecond
)

var lines = map[string][]string{
	"vi": {
		"Chào Mochi, hôm nay bạn có khỏe không?",
		"Bạn thích ăn món gì nhất?",
		"Kể cho mình nghe một câu chuyện ngắn về một chú mèo nhé.",
		"Mình vừa mua cái áo giá hai trăm năm mươi nghìn đồng, bạn thấy có đắt không?",
		"Thôi mình đi ngủ đây, chúc bạn ngủ ngon.",
		// Digits: are they read out in the right language?
		"Hẹn bạn lúc 7:30 ngày 17/12, vé giá 250.000 đồng nhé.",
	},
	"en": {
		"Hi Mochi, how are you today?",
		"What is your favorite food?",
		"Tell me a short story about a cat.",
		"I just paid twenty five dollars for a shirt. Is that a lot?",
		"I'm going to bed now, good night.",
		"Let's meet at 7:30 on 12/17, tickets are $25.",
	},
}

func main() {
	server := flag.String("server", "", "URL of a running voice-agent; empty times the providers")
	rounds := flag.Int("rounds", 2, "times to go through the test sentences")
	flag.Parse()
	if err := run(*server, *rounds); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
}

func run(server string, rounds int) error {
	if err := config.LoadDotEnv(".env"); err != nil {
		return err
	}
	c, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	client := xai.Client{APIKey: c.XAIKey, URL: xai.DefaultURL}

	p := &probe{stats: map[string][]time.Duration{}}
	sentences := lines[c.Language]
	voices, err := p.synthesize(ctx, client, c, sentences)
	if err != nil {
		return err
	}
	if server == "" {
		for range rounds {
			if err := p.chat(ctx, c, sentences); err != nil {
				return err
			}
			if err := p.recognize(ctx, client, c.Language, sentences, voices); err != nil {
				return err
			}
		}
	} else if err := p.converse(ctx, server, c.APIKey, rounds, voices); err != nil {
		return err
	}
	p.report()
	return nil
}

type probe struct {
	order []string
	stats map[string][]time.Duration
}

func (p *probe) add(name string, d time.Duration) {
	if _, ok := p.stats[name]; !ok {
		p.order = append(p.order, name)
	}
	p.stats[name] = append(p.stats[name], d)
}

func (p *probe) report() {
	fmt.Printf("\n%-44s %5s %8s %8s %8s\n", "milliseconds", "n", "p50", "p90", "max")
	for _, name := range p.order {
		values := slices.Sorted(slices.Values(p.stats[name]))
		at := func(q float64) int64 { return values[int(q*float64(len(values)-1)+0.5)].Milliseconds() }
		fmt.Printf("%-44s %5d %8d %8d %8d\n", name, len(values), at(0.5), at(0.9), at(1))
	}
}

// synthesize speaks the test sentences and returns them as 16 kHz audio.
func (p *probe) synthesize(ctx context.Context, client xai.Client, c config.Config, sentences []string) ([][]byte, error) {
	tts := client.NewTTS(c.Language, c.Voice)
	defer tts.Close()
	started := time.Now()
	if err := tts.Warm(ctx); err != nil {
		return nil, err
	}
	p.add("tts: connect", time.Since(started))
	var voices [][]byte
	for _, sentence := range sentences {
		started := time.Now()
		var audio []byte
		// Word by word, about as fast as the model writes.
		parts := make(chan xai.TextPart)
		go func() {
			defer close(parts)
			for word := range strings.SplitAfterSeq(sentence, " ") {
				parts <- xai.TextPart{Text: word}
				time.Sleep(15 * time.Millisecond)
			}
			parts <- xai.TextPart{End: true}
		}()
		err := tts.Stream(ctx, parts, func(_ int, pcm []byte) error {
			if audio == nil {
				p.add("tts: first word to first audio", time.Since(started))
			}
			audio = append(audio, pcm...)
			return nil
		})
		if err != nil {
			return nil, err
		}
		length := time.Duration(len(audio)/2) * time.Second / 24000
		fmt.Printf("tts  %.1fs of speech in %.1fs  %s\n", length.Seconds(), time.Since(started).Seconds(), sentence)
		voices = append(voices, trimSilence(downsample(audio)))
	}
	return voices, nil
}

func (p *probe) chat(ctx context.Context, c config.Config, sentences []string) error {
	client := deepseek.New(c.DeepSeekKey, deepseek.DefaultURL)
	for _, sentence := range sentences {
		started, first := time.Now(), true
		_, err := client.Stream(ctx, []deepseek.Message{
			{Role: "system", Content: "You are a friendly voice companion. Answer in one or two short sentences."},
			{Role: "user", Content: sentence},
		}, func(string) error {
			if first {
				first = false
				p.add("llm: request to first text", time.Since(started))
			}
			return nil
		})
		if err != nil {
			return err
		}
		p.add("llm: request to end", time.Since(started))
	}
	return nil
}

// recognize streams each sentence in real time and finalizes it the way the
// server does.
func (p *probe) recognize(ctx context.Context, client xai.Client, language string, sentences []string, voices [][]byte) error {
	started := time.Now()
	stt, err := client.DialSTT(ctx, language)
	if err != nil {
		return err
	}
	defer stt.Close()
	p.add("stt: connect", time.Since(started))

	type result struct {
		xai.Transcript
		err error
		at  time.Time
	}
	results := make(chan result, 16)
	go func() {
		for {
			transcript, err := stt.Next(ctx)
			results <- result{transcript, err, time.Now()}
			if err != nil {
				return
			}
		}
	}()
	quiet := func(length time.Duration) []byte { return make([]byte, int(length/frameTime)*frameBytes) }
	send := func(audio []byte) error {
		return stream(ctx, audio, func(frame []byte) error { return stt.Send(ctx, frame) })
	}

	// Does a finalize with no speech get an answer?
	if err := errors.Join(send(quiet(time.Second)), stt.Finalize(ctx), send(quiet(time.Second))); err != nil {
		return err
	}
	select {
	case r := <-results:
		if r.err != nil {
			return r.err
		}
		fmt.Printf("stt  finalize on silence answers %q, %d words\n", r.Text, len(r.Words))
	default:
		fmt.Println("stt  finalize on silence gets no answer")
	}

	// The server relies on word times counting from the start of the stream.
	previous := 0.0
	for i, audio := range voices {
		if err := errors.Join(send(audio), send(quiet(turnSilence))); err != nil {
			return err
		}
		finalized := time.Now()
		if err := stt.Finalize(ctx); err != nil {
			return err
		}
		// Audio keeps flowing while the server waits.
		waiting, stop := context.WithCancel(ctx)
		flowing := make(chan struct{})
		go func() {
			defer close(flowing)
			for waiting.Err() == nil {
				_ = send(quiet(frameTime))
			}
		}()
		select {
		case r := <-results:
			if r.err != nil {
				stop()
				return r.err
			}
			p.add("stt: finalize to transcript", r.at.Sub(finalized))
			fmt.Printf("stt  %4d ms  said: %s\n              heard: %s\n", r.at.Sub(finalized).Milliseconds(), sentences[i], r.Text)
			if len(r.Words) > 0 {
				first := r.Words[0].Start
				fmt.Printf("              words from %.2f s, utterance %.2f-%.2f s\n", first, r.Start, r.End)
				if first <= previous {
					fmt.Println("              WARNING: word times do not count from the start of the stream")
				}
				previous = first
			}
		case <-time.After(5 * time.Second):
			fmt.Printf("stt  no transcript in 5 s: %s\n", sentences[i])
		}
		stop()
		<-flowing
	}
	return nil
}

// converse talks to a server the way the clients do.
func (p *probe) converse(ctx context.Context, server, key string, rounds int, voices [][]byte) error {
	conn, err := open(ctx, strings.TrimRight(server, "/"), key)
	if err != nil {
		return err
	}
	defer conn.CloseNow()

	events := make(chan event, 1024)
	go func() {
		defer close(events)
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			e := event{at: time.Now(), audio: kind == websocket.MessageBinary, bytes: len(data)}
			if !e.audio && (json.Unmarshal(data, &e) != nil || json.Unmarshal(data, &e.fields) != nil) {
				continue
			}
			events <- e
		}
	}()
	// The microphone never stops: speech when there is some, else silence.
	speech := make(chan []byte)
	spoken := make(chan time.Time, 1)
	go func() {
		for ctx.Err() == nil {
			select {
			case audio := <-speech:
				_ = stream(ctx, audio, func(frame []byte) error { return conn.Write(ctx, websocket.MessageBinary, frame) })
				spoken <- time.Now()
			default:
				_ = stream(ctx, make([]byte, frameBytes), func(frame []byte) error { return conn.Write(ctx, websocket.MessageBinary, frame) })
			}
		}
	}()

	// The greeting.
	if _, err := await(events, "response.completed"); err != nil {
		return err
	}
	var playing time.Time
	for range rounds {
		for _, audio := range voices {
			// Let the previous reply finish, as a polite user does.
			time.Sleep(time.Until(playing) + time.Second)
			speech <- audio
			reply, err := await(events, "response.completed")
			if err != nil {
				return err
			}
			ended := <-spoken
			fmt.Printf("you    %s\nMochi  %s\n", reply.transcript, reply.Text)
			if reply.Status != "completed" || reply.firstAudio.IsZero() {
				fmt.Printf("       (%s)\n", reply.Status)
				continue
			}
			p.add("call: end of speech to first audio", reply.firstAudio.Sub(ended))
			measured, err := await(events, "response.metrics")
			if err != nil {
				return err
			}
			for _, name := range []string{"end_of_utterance_ms", "transcription_ms", "llm_ttft_ms", "tts_ttfb_ms", "e2e_latency_ms"} {
				if value, ok := measured.fields[name].(float64); ok {
					p.add("server: "+strings.TrimSuffix(name, "_ms"), time.Duration(value)*time.Millisecond)
				}
			}
			playing = reply.firstAudio.Add(time.Duration(reply.audio/2) * time.Second / 24000)
		}
	}

	// Talk over a reply: ask for a story, then speak as it starts to play.
	time.Sleep(time.Until(playing) + time.Second)
	speech <- voices[2]
	if _, err := await(events, "output_audio.started"); err != nil {
		return err
	}
	<-spoken
	time.Sleep(time.Second)
	started := time.Now()
	speech <- voices[1]
	for {
		e, ok := <-events
		if !ok {
			return errors.New("the server closed the call")
		}
		if e.Type == "input_audio.speech_started" {
			p.add("call: interruption to stop", e.at.Sub(started))
			break
		}
	}
	// Nothing of the interrupted story may leak into the next replies.
	for _, again := range []bool{false, true} {
		if again {
			time.Sleep(time.Until(playing) + time.Second)
			speech <- voices[0]
		}
		reply, err := await(events, "response.completed")
		if err != nil {
			return err
		}
		<-spoken
		length := time.Duration(reply.audio/2) * time.Second / 24000
		fmt.Printf("after the interruption\nyou    %s\nMochi  %s\n       (%s, %.1f s of speech)\n", reply.transcript, reply.Text, reply.Status, length.Seconds())
		playing = reply.firstAudio.Add(length)
	}
	return conn.Close(websocket.StatusNormalClosure, "client_closed")
}

func open(ctx context.Context, server, key string) (*websocket.Conn, error) {
	body, _ := json.Marshal(map[string]any{
		"external_user_id": "probe", "mode": "standard", "turn_detection": "server_vad",
		"emotion": true, "include_metrics": true,
		"input_audio_format":  map[string]any{"codec": "pcm_s16le", "sample_rate_hz": 16000, "channels": 1},
		"output_audio_format": map[string]any{"codec": "pcm_s16le", "sample_rate_hz": 24000, "channels": 1},
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/v1/voice/sessions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		reason, _ := io.ReadAll(io.LimitReader(response.Body, 500))
		return nil, fmt.Errorf("create session: status %d: %s", response.StatusCode, bytes.TrimSpace(reason))
	}
	var grant struct {
		Token string `json:"token"`
		URL   string `json:"websocket_url"`
	}
	if err := json.NewDecoder(response.Body).Decode(&grant); err != nil {
		return nil, err
	}
	conn, _, err := websocket.Dial(ctx, grant.URL, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(-1)
	for _, message := range []map[string]string{
		{"type": "session.start", "token": grant.Token},
		{"type": "input_audio.start"},
	} {
		data, _ := json.Marshal(message)
		if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
			return nil, err
		}
		if message["type"] != "session.start" {
			continue
		}
		if _, data, err = conn.Read(ctx); err != nil || !bytes.Contains(data, []byte("session.created")) {
			return nil, fmt.Errorf("the session did not start: %s %v", data, err)
		}
	}
	return conn, nil
}

type event struct {
	Type       string `json:"type"`
	Status     string `json:"status"`
	Text       string `json:"text"`
	Transcript string `json:"transcript"`
	Error      struct{ Code string }
	at         time.Time
	audio      bool
	bytes      int
	fields     map[string]any
}

type reply struct {
	event
	transcript string
	firstAudio time.Time
	audio      int
}

// await collects a reply until an event of the given type.
func await(events <-chan event, kind string) (reply, error) {
	var r reply
	timeout := time.After(time.Minute)
	for {
		select {
		case e, ok := <-events:
			switch {
			case !ok:
				return r, errors.New("the server closed the call")
			case e.audio:
				if r.firstAudio.IsZero() {
					r.firstAudio = e.at
				}
				r.audio += e.bytes
			case e.Type == "transcript.completed":
				r.transcript = e.Transcript
			case e.Type == "error":
				fmt.Println("error ", e.Error.Code)
			}
			if e.Type == kind {
				r.event = e
				return r, nil
			}
		case <-timeout:
			return r, fmt.Errorf("no %s in a minute", kind)
		}
	}
}

// stream sends audio in frames at the speed it was spoken.
func stream(ctx context.Context, audio []byte, send func([]byte) error) error {
	tick := time.NewTicker(frameTime)
	defer tick.Stop()
	for frame := range slices.Chunk(audio, frameBytes) {
		if err := send(frame); err != nil {
			return err
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// trimSilence drops the silence that ends synthesized speech, about 300 ms,
// so that the end of a clip is the end of speech and the latency clock starts
// there.
func trimSilence(pcm []byte) []byte {
	const window = 320 // 20 ms at 16 kHz
	end := len(pcm) / 2
	for end > window {
		var energy float64
		for i := end - window; i < end; i++ {
			v := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
			energy += v * v
		}
		if energy/window > 300*300 {
			break
		}
		end -= window
	}
	return pcm[:2*end]
}

// downsample converts 24 kHz PCM16 to 16 kHz by linear interpolation, good
// enough for test speech.
func downsample(pcm []byte) []byte {
	sample := func(i int) int { return int(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) }
	n := len(pcm) / 2
	out := make([]byte, 0, len(pcm)*2/3)
	for i := 0; i*3/2+1 < n; i++ {
		value := sample(i * 3 / 2)
		if i%2 == 1 {
			value = (value + sample(i*3/2+1)) / 2
		}
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(value)))
	}
	return out
}
