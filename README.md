<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
  <img src="assets/banner-light.svg" alt="voice-agent: talk to an AI and interrupt it, in Vietnamese or English. One Go binary." width="880">
</picture>

[![CI](https://github.com/assistant-core/voice-agent/actions/workflows/ci.yml/badge.svg)](https://github.com/assistant-core/voice-agent/actions/workflows/ci.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/assistant-core/voice-agent?logo=go&logoColor=white&cacheSeconds=86400)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Voice API](https://img.shields.io/badge/protocol-%2Fv1%2Fvoice-6a4ce2)](https://docs.assistantcore.com/en/developers/voice-api)

**[Quick start](#quick-start)** · **[How it works](#how-it-works)** · **[Clients](#clients)** · **[Configuration](#configuration)** · **[Deploy](#deploy)**

</div>

A small, self-hosted voice server. Clients stream the microphone over a
WebSocket and get speech back: it hears when you stop, transcribes, asks a chat
model and speaks the answer, and you can cut in at any time. One binary, one
provider per step, no database.

- **Fast**: about 1.5 s from the end of your sentence to the first audio,
  because every step streams and the answer is prepared during your pause.
- **Interruptible**: talk over it and it stops, forgets what you did not hear,
  and listens. A cough does not count.
- **Small**: one static 10 MB image, no cgo, no GPU. Voice activity detection
  ([Silero](https://github.com/snakers4/silero-vad)) runs in process.
- **Compatible**: it speaks the [Voice API](https://docs.assistantcore.com/en/developers/voice-api)
  protocol, so existing clients work without changes.

| Step | Provider |
| :--- | :--- |
| Voice activity | [Silero VAD](https://github.com/snakers4/silero-vad) in pure Go ([govad](https://github.com/zserge/govad)) |
| Speech to text | [xAI](https://docs.x.ai/developers/model-capabilities/audio/speech-to-text) `grok-voice-transcribe-2.0` |
| Chat | [DeepSeek](https://api-docs.deepseek.com) `deepseek-flash` |
| Text to speech | [xAI](https://docs.x.ai/developers/model-capabilities/audio/text-to-speech) |

## Quick start

You need Go 1.27 or newer, an [xAI API key](https://console.x.ai) and a
[DeepSeek API key](https://platform.deepseek.com).

```bash
git clone https://github.com/assistant-core/voice-agent && cd voice-agent
```

```bash
cp .env.example .env
```

Fill in the three keys in `.env`. `API_KEY` is one you make up, for example with
`openssl rand -hex 32`. Then:

```bash
go run .
```

Talk to it with [character-web](https://github.com/assistant-core/character-web):
in its `.env`, set `ASSISTANTCORE_API_URL=http://localhost:8080` and
`ASSISTANTCORE_API_KEY` to your `API_KEY`, run `npm install && npm run dev`, and
open http://localhost:3040.

## How it works

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant A as voice-agent
    participant S as xAI STT
    participant L as DeepSeek
    participant T as xAI TTS
    C->>A: microphone, 16 kHz PCM
    A->>S: the same audio, streamed
    Note over A: 160 ms of silence
    A->>S: finalize
    S-->>A: transcript
    A->>L: conversation so far
    L-->>A: text, token by token
    A->>T: text, as it arrives
    Note over A: 700 ms of silence: the turn is over
    T-->>A: audio
    A-->>C: audio, captions, emotion
```

- **Turns** ([`turn.go`](internal/voice/turn.go)): 700 ms of silence ends a
  turn. Over a reply, it takes 500 ms of speech to interrupt.
- **Preparing the answer** ([`session.go`](internal/voice/session.go)): after
  160 ms of silence the server already asks for the transcript, the model and
  the voice. If you go on talking, that answer is dropped and the client never
  hears of it.
- **Streaming** ([`response.go`](internal/voice/response.go)): text goes to the
  voice as the model writes it, and sentences follow each other without waiting
  for audio.
- **Interruptions**: the model and the voice stop at once, and the conversation
  keeps only the sentences that were heard.
- **Emotion** ([`emotion.go`](internal/voice/emotion.go)): the model opens each
  reply with an emoji, which becomes one of 20 expressions and is not read out.
- **One owner per call**: a single goroutine holds the state of a call, and
  everything else sends it events.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/latency-dark.svg">
  <img src="assets/latency-light.svg" alt="Time from the end of speech to the first audio. Before, one step after another: 512 ms of silence, 317 ms speech to text, 529 ms to the model's first text, 701 ms to the voice's first audio; 2.16 s measured end to end. Now, streaming with the answer prepared during silence: 160, 315, 406 and 622 ms; 1.48 s end to end." width="880">
</picture>

Measured from one laptop; most of the time is the providers and the network to
them, so run the server close to them and measure yourself with
[`cmd/probe`](cmd/probe/main.go).

## Clients

Your backend creates a session with the API key and gives the client a
single-use token; the client streams audio over the WebSocket. The
[Voice API docs](https://docs.assistantcore.com/en/developers/voice-api)
describe every event.

| Client | Platform |
| :--- | :--- |
| [character-web](https://github.com/assistant-core/character-web) | A 3D character in the browser, with the backend that creates sessions |
| [character-ios](https://github.com/assistant-core/character-ios) | The same character as a native iOS app |

<details>
<summary><b>What the server supports</b></summary>

| | Supported |
| :--- | :--- |
| Mode | `standard` |
| Turn detection | `server_vad`: the client streams the microphone without pause |
| Audio in | `pcm_s16le`, 16 kHz, mono |
| Audio out | `pcm_s16le`, 24 kHz, mono |
| Options | `language`, `emotion`, `include_metrics`, `conversation_id`, `max_session_seconds` |

Not supported yet: `realtime` mode, `manual` turns, Opus, files and tools. A
server has one persona; run another one for another character.

</details>

## Configuration

Settings come from the environment, or from `.env` in the working directory.

<details>
<summary><b>All variables</b></summary>

| Variable | Meaning |
| :--- | :--- |
| `API_KEY` | Required. The key your backend sends to create sessions. |
| `XAI_API_KEY`, `DEEPSEEK_API_KEY` | Required. They never leave the server. |
| `PORT` | Listen port, default `8080`. |
| `PUBLIC_URL` | URL clients use to reach this server, default `http://localhost:$PORT`. For a phone, an address it can reach, such as `http://192.168.1.10:8080`. |
| `ALLOWED_ORIGINS` | Websites that may open the voice socket, comma separated. Default `http://localhost:3040`. |
| `DEFAULT_LANGUAGE` | `vi` (default) or `en`. A session can ask for the other one. |
| `TTS_VOICE` | An [xAI voice](https://docs.x.ai/developers/model-capabilities/audio/text-to-speech#voices), default `eve`. |
| `PERSONA_FILE` | A text file that replaces [`persona.md`](persona.md), who the agent is. |
| `GREETING` | What the agent says first. Empty for nothing. |
| `MAX_SESSIONS` | Calls at the same time, default `40`. xAI allows 50 speech sessions per team. |

</details>

## Deploy

```bash
docker build -t voice-agent .
```

```bash
docker run -p 8080:8080 --env-file .env voice-agent
```

- Put it behind HTTPS, with a proxy that passes WebSockets, and set
  `PUBLIC_URL` and `ALLOWED_ORIGINS`.
- Every call spends your provider credits. Keep `API_KEY` on your backend,
  limit sessions per visitor there, and set spending limits with both providers.
- Run one instance: sessions and conversations live in its memory, for an hour
  after their last use.
- Audio goes to xAI, and text to xAI and DeepSeek. The server writes neither to
  disk nor to its logs.

## Development

The tests run against fake providers and need no keys:

```bash
go test -race ./...
```

Measure the real providers, then a whole conversation with a running server.
Both use the keys in `.env` and cost a few cents:

```bash
go run ./cmd/probe
```

```bash
go run ./cmd/probe -server http://localhost:8080
```

| Path | What is there |
| :--- | :--- |
| [`internal/api`](internal/api) | Sessions, tokens and the WebSocket |
| [`internal/voice`](internal/voice) | One call: turns, replies, emotion, memory |
| [`internal/xai`](internal/xai), [`internal/deepseek`](internal/deepseek) | Provider clients |
| [`cmd/probe`](cmd/probe) | Latency measurements |

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Report
security issues privately, as the [security policy](https://github.com/assistant-core/.github/blob/main/SECURITY.md)
explains.

## Acknowledgements

The design borrows ideas from [Pipecat](https://github.com/pipecat-ai/pipecat),
[LiveKit Agents](https://github.com/livekit/agents),
[StreamCore](https://github.com/streamcoreai/streamcore-server) and
[xiaozhi-esp32-server-golang](https://github.com/hackers365/xiaozhi-esp32-server-golang),
and runs [Silero VAD](https://github.com/snakers4/silero-vad) through
[govad](https://github.com/zserge/govad).

## License

[MIT](LICENSE)
