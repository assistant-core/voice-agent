# voice-agent

A small, self-hosted voice server in Go. Clients stream the microphone over a
WebSocket and get speech back: it hears when you stop, transcribes, asks a chat
model and speaks the answer, and you can interrupt at any time. One binary, one
provider per step, no database. Vietnamese and English.

| Step | Provider |
| :--- | :--- |
| Voice activity | [Silero VAD](https://github.com/snakers4/silero-vad), in process ([govad](https://github.com/zserge/govad)) |
| Speech to text | [xAI](https://docs.x.ai/developers/model-capabilities/audio/speech-to-text) `grok-voice-transcribe-2.0` |
| Chat | [DeepSeek](https://api-docs.deepseek.com) `deepseek-flash` |
| Text to speech | [xAI](https://docs.x.ai/developers/model-capabilities/audio/text-to-speech) |

It works with any client of the
[Voice API](https://docs.assistantcore.com/en/developers/voice-api)
(`/v1/voice`) that stays within the [supported part](#clients). Two open-source
ones run on it unchanged:
[character-web](https://github.com/assistant-core/character-web) and
[character-ios](https://github.com/assistant-core/character-ios).

## Run locally

Requires Go 1.27 or newer, an [xAI API key](https://console.x.ai) and a
[DeepSeek API key](https://platform.deepseek.com).

Create the settings file and fill in the three keys. `API_KEY` is one you make
up, for example with `openssl rand -hex 32`.

```bash
cp .env.example .env
```

```bash
go run .
```

To talk to it, use [character-web](https://github.com/assistant-core/character-web):
in its `.env`, set `ASSISTANTCORE_API_URL=http://localhost:8080` and
`ASSISTANTCORE_API_KEY` to your `API_KEY`, run `npm install && npm run dev`, and
open http://localhost:3040.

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

## Clients

Your backend creates a session with the API key and hands the client the
single-use token; the [Voice API docs](https://docs.assistantcore.com/en/developers/voice-api)
describe every event.

| | Supported |
| :--- | :--- |
| Mode | `standard` |
| Turn detection | `server_vad`: the client streams the microphone without pause |
| Audio in | `pcm_s16le`, 16 kHz, mono |
| Audio out | `pcm_s16le`, 24 kHz, mono |
| Options | `language`, `emotion`, `include_metrics`, `conversation_id`, `max_session_seconds` |

Not supported: `realtime` mode, `manual` turns, Opus, files and tools. A server
has one persona; run another one for another character.

## Deploy

```bash
docker build -t voice-agent .
```

```bash
docker run -p 8080:8080 --env-file .env voice-agent
```

- Put it behind HTTPS, with a proxy that passes WebSockets, and set
  `PUBLIC_URL` and `ALLOWED_ORIGINS`.
- Every call spends your provider credits. Keep `API_KEY` on your backend, limit
  sessions per visitor there, and set spending limits with both providers.
- Run one instance: sessions and conversations live in its memory, for an hour
  after their last use.
- Audio goes to xAI, and text to xAI and DeepSeek. This server writes neither to
  disk nor to its logs.

## How it works

```
client                      voice-agent                     providers
  mic 16 kHz PCM ═════════▶ VAD ── silence ──▶ finalize ──▶ xAI STT
                            transcript ───────────────────▶ DeepSeek
  speaker 24 kHz PCM ◀═════ audio, captions, emotion ◀───── xAI TTS
```

- **Turns** (`internal/voice/turn.go`): 700 ms of silence ends a turn. Over a
  reply, it takes 500 ms of speech to interrupt, so a cough does not.
- **Preparing the answer** (`internal/voice/session.go`): after 160 ms of silence
  the server already asks for the transcript, the model and the voice. If you go
  on talking, that answer is dropped and the client never hears of it; a pause
  inside a sentence can cost an extra request.
- **Streaming** (`internal/voice/response.go`): text goes to the voice as the
  model writes it, and sentences follow each other without waiting for audio.
- **Interruptions**: the model and the voice stop at once, and the conversation
  keeps only the sentences that were heard.
- **Emotion** (`internal/voice/emotion.go`): the model opens each reply with an
  emoji, which becomes one of 20 expressions and is not read out.

**Latency**, from the end of speech to the first audio sent: 1.5 s median, 1.7 s
at the 90th percentile, over 18 Vietnamese turns from one laptop. Most of it is
the providers and the network to them, so run the server close to them.

The design borrows ideas from [Pipecat](https://github.com/pipecat-ai/pipecat),
[LiveKit Agents](https://github.com/livekit/agents),
[StreamCore](https://github.com/streamcoreai/streamcore-server) and
[xiaozhi-esp32-server-golang](https://github.com/hackers365/xiaozhi-esp32-server-golang).

## Test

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

## License

[MIT](LICENSE)
