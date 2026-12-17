package voice

// Audio formats of the protocol: 16-bit little-endian mono PCM.
const (
	InputRate  = 16000
	OutputRate = 24000
)

// Error codes a client can receive, as documented for /v1/voice.
const (
	CodeInvalidEvent         = "INVALID_EVENT"
	CodeInvalidEventOrder    = "INVALID_EVENT_ORDER"
	CodeEventTooLarge        = "EVENT_TOO_LARGE"
	CodeInvalidToken         = "INVALID_SESSION_TOKEN"
	CodeConversationNotFound = "CONVERSATION_NOT_FOUND"
	CodeRateLimited          = "RATE_LIMITED"
	CodeEventRate            = "EVENT_RATE_EXCEEDED"
	CodeByteRate             = "BYTES_RATE_EXCEEDED"
	CodeAudioLimit           = "INPUT_AUDIO_LIMIT_EXCEEDED"
	CodeIdle                 = "IDLE_TIMEOUT"
	CodeDuration             = "SESSION_DURATION_EXCEEDED"
	CodeResponseInProgress   = "RESPONSE_IN_PROGRESS"
	CodeNoSpeech             = "NO_SPEECH"
	CodeUpstream             = "UPSTREAM_UNAVAILABLE"
)

// How a response ended.
const (
	statusCompleted  = "completed"
	statusCancelled  = "cancelled"
	statusIncomplete = "incomplete"
	statusFailed     = "failed"
)

// ClientEvent is any JSON message from the client.
type ClientEvent struct {
	Type           string `json:"type"`
	Token          string `json:"token"`
	ConversationID string `json:"conversation_id"`
	Text           string `json:"text"`
}

// Event is a JSON message to the client. The session adds the sequence.
type Event map[string]any

// ErrorEvent builds an error message.
func ErrorEvent(code, message string, retryable bool) Event {
	return Event{"type": "error", "error": map[string]any{
		"code": code, "message": message, "retryable": retryable,
	}}
}
