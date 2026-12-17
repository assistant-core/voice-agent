package voice

import "encoding/binary"

// Turn detection follows the usual Silero VAD recipe, the one Pipecat and
// LiveKit Agents document: a speech threshold with a lower one to leave, a
// minimum run of speech to start, and a stretch of silence to stop.
const (
	vadFrame = 512 // samples, 32 ms
	// Speech is likely above enter and over below leave.
	vadEnter = 0.5
	vadLeave = 0.35

	// Speech needed to start a turn: about 100 ms, or 500 ms over a reply, so
	// that a cough or an "uh-huh" does not cut it off.
	startFrames     = 3
	interruptFrames = 16
	// Silence that ends a turn, about 700 ms. Long before that, after 160 ms,
	// the answer is prepared in case the turn is over. It takes longer than the
	// rest of the silence, so a patient limit does not make replies slower.
	stopFrames  = 22
	pauseFrames = 5
	// A shorter gap does not restart the count towards a new turn.
	gapFrames = 4
)

type edge int

const (
	noEdge edge = iota
	speechStarted
	speechPaused  // silent for a moment: perhaps the end
	speechResumed // it was not
	speechStopped
)

// turnDetector finds where the user starts and stops talking.
type turnDetector struct {
	// probability of speech in one frame of samples in [-1, 1].
	probability func([]float32) float32

	pending  []float32
	position int64 // samples analyzed so far
	talking  bool
	paused   bool
	voiced   int
	silent   int
	// since is the position where the current run of speech began.
	since int64
}

// push analyzes PCM16 audio. onEdge runs at each change with the position, in
// samples, where the speech really began or ended. replying is asked for every
// frame, since an edge can change the answer.
func (d *turnDetector) push(pcm []byte, replying func() bool, onEdge func(edge, int64)) {
	for i := 0; i+1 < len(pcm); i += 2 {
		d.pending = append(d.pending, float32(int16(binary.LittleEndian.Uint16(pcm[i:])))/32768)
		if len(d.pending) < vadFrame {
			continue
		}
		p := d.probability(d.pending)
		d.pending = d.pending[:0]
		d.position += vadFrame
		if e, at := d.step(p, replying()); e != noEdge {
			onEdge(e, at)
		}
	}
}

func (d *turnDetector) step(p float32, replying bool) (edge, int64) {
	switch {
	case p >= vadEnter:
		if d.voiced == 0 {
			d.since = d.position - vadFrame
		}
		d.voiced++
		d.silent = 0
	case p < vadLeave:
		d.silent++
	}
	if d.talking {
		quietSince := d.position - int64(d.silent)*vadFrame
		switch {
		case d.silent >= stopFrames:
			d.talking, d.paused, d.voiced = false, false, 0
			return speechStopped, quietSince
		case d.silent >= pauseFrames && !d.paused:
			d.paused = true
			return speechPaused, quietSince
		case d.silent == 0 && d.paused:
			d.paused = false
			return speechResumed, d.position - vadFrame
		}
		return noEdge, 0
	}
	if d.silent >= gapFrames {
		d.voiced = 0
	}
	need := startFrames
	if replying {
		need = interruptFrames
	}
	if d.voiced < need {
		return noEdge, 0
	}
	d.talking = true
	return speechStarted, d.since
}
