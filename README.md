# character-server

A small voice server in Go for a character you can talk to. It finds when you
speak, transcribes it, asks a chat model and speaks the answer, and you can
interrupt at any time. One binary, one provider per step, no database.

It is the self-hosted backend of
[character-web](https://github.com/assistant-core/character-web) and
[character-ios](https://github.com/assistant-core/character-ios): it speaks the
part of the [Voice API](https://docs.assistantcore.com/en/developers/voice-api)
(`/v1/voice`) that they use, so both run on it unchanged. Vietnamese and
English.

| Step | Provider |
| :--- | :--- |
| Voice activity | [Silero VAD](https://github.com/snakers4/silero-vad), in process ([govad](https://github.com/zserge/govad)) |
| Speech to text | [xAI](https://docs.x.ai/developers/model-capabilities/audio/speech-to-text) `grok-voice-transcribe-2.0` |
| Chat | [DeepSeek](https://api-docs.deepseek.com) `deepseek-flash` |
| Text to speech | [xAI](https://docs.x.ai/developers/model-capabilities/audio/text-to-speech) |

## Run locally

Requires Go 1.27 or newer, an [xAI API key](https://console.x.ai) and a
[DeepSeek API key](https://platform.deepseek.com).

1. Create the settings file and fill in the three keys. `API_KEY` is one you
   make up, for example with `openssl rand -hex 32`.

```bash
cp .env.example .env
```

2. Start the server.

```bash
go run .
```

3. In a checkout of [character-web](https://github.com/assistant-core/character-web),
   set `ASSISTANTCORE_API_URL=http://localhost:8080` and
   `ASSISTANTCORE_API_KEY` to your `API_KEY` in `.env`, then run it and open
   http://localhost:3040.

```bash
npm install && npm run dev
```

The iOS app gets its sessions from character-web, so it needs nothing else in
the simulator. On a phone, also set `PUBLIC_URL` to an address the phone can
reach, such as `http://192.168.1.10:8080`.

| Variable | Meaning |
| :--- | :--- |
| `API_KEY` | Required. The key your backend sends to create sessions. |
| `XAI_API_KEY`, `DEEPSEEK_API_KEY` | Required. Provider keys; they never leave the server. |
| `PORT` | Listen port, default `8080`. |
| `PUBLIC_URL` | URL clients use to reach this server, default `http://localhost:$PORT`. Use the same host in character-web's `ASSISTANTCORE_API_URL`: its page may only connect there. |
| `ALLOWED_ORIGINS` | Websites that may open the voice socket, comma separated. Default `http://localhost:3040`. |
| `DEFAULT_LANGUAGE` | `vi` (default) or `en`. A session can ask for the other one. |
| `TTS_VOICE` | An [xAI voice](https://docs.x.ai/developers/model-capabilities/audio/text-to-speech#voices), default `eve`. |
| `GREETING` | What the character says first. Empty for nothing. |
| `PERSONA_FILE` | A text file that replaces [`persona.md`](persona.md). |
| `MAX_SESSIONS` | Calls at the same time, default `40`. xAI allows 50 speech sessions per team. |

## Deploy

```bash
docker build -t character-server .
```

```bash
docker run -p 8080:8080 --env-file .env character-server
```

- Put it behind HTTPS and set `PUBLIC_URL=https://…` and `ALLOWED_ORIGINS`.
  The proxy must pass WebSockets.
- Every call spends your provider credits. Keep `API_KEY` on your backend,
  limit sessions per visitor there (character-web does, per IP), and set
  spending limits with both providers.
- Run one instance: sessions and conversations live in its memory.
- Audio goes to xAI and text to xAI and DeepSeek. This server writes neither
  to disk nor to its logs.

## How it works

```
client                      character-server                     providers
  POST /v1/voice/sessions ▶ single-use token (via your backend)
  mic 16 kHz PCM ═════════▶ VAD ─ turn ended ─▶ finalize ──────▶ xAI STT
                            sentences ◀── text ── transcript ──▶ DeepSeek
  speaker 24 kHz PCM ◀═════ audio, captions, emotion ◀────────── xAI TTS
```

- **API** (`internal/api/`): creates sessions with the API key, then accepts the
  WebSocket with a token that works once, for two minutes.
- **Call** (`internal/voice/session.go`): one goroutine owns the state of a call
  and everything else sends it events.
- **Turns** (`internal/voice/turn.go`): 500 ms of silence ends a turn. If you
  speak again before the answer is heard, it is dropped and the next one covers
  both parts. While the character talks, it takes 500 ms of speech to interrupt, so a cough does not.
- **Preparing the answer**: after 160 ms of silence the server already asks for
  the transcript, the model and the voice. If the silence lasts, the answer is
  well on its way; if you go on talking, it is dropped and the client never
  hears of it. A pause inside a sentence can therefore cost an extra model and
  speech request.
- **Replies** (`internal/voice/response.go`): everything streams. Each piece of
  text goes to the voice as the model writes it, and the next sentence is sent
  without waiting for the audio of the one before.
- **Interruptions**: the model request is canceled and the voice connection is
  cleared but stays open. The conversation keeps only the sentences that were
  heard.
- **Emotion** (`internal/voice/emotion.go`): the model opens each reply with an
  emoji, which becomes one of 20 expressions and is not read out.
- **Memory** (`internal/voice/history.go`): conversations stay in memory for an
  hour, so a client can call back and go on.

### Latency

From the end of speech to the first audio sent, measured with `cmd/probe` on one
laptop over 11 turns in Vietnamese: **1.5 s** median, 1.7 s at the 90th
percentile. Most of it is the providers and the network to them, so run the
server close to them and measure again. Sessions created with
`include_metrics: true` report every stage of every reply.

Not supported: `realtime` mode, `manual` turn detection, Opus, files and tools.

The design borrows ideas from
[Pipecat](https://github.com/pipecat-ai/pipecat),
[LiveKit Agents](https://github.com/livekit/agents),
[StreamCore](https://github.com/streamcoreai/streamcore-server) and
[xiaozhi-esp32-server-golang](https://github.com/hackers365/xiaozhi-esp32-server-golang).

## Test

The tests run the real clients against fake providers and need no keys:

```bash
go test -race ./...
```

Measure the providers from where you are, then a whole conversation with a
running server. Both use the keys in `.env` and cost a few cents:

```bash
go run ./cmd/probe
```

```bash
go run ./cmd/probe -server http://localhost:8080
```

## License

[MIT](LICENSE)
