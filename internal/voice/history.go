package voice

import (
	"sync"
	"time"

	"github.com/assistant-core/character-server/internal/deepseek"
)

const (
	conversationTTL  = time.Hour
	maxConversations = 5000
	// The model sees this many of the latest messages.
	maxMessages = 40
)

// Conversation is what was said, so that a call can continue an earlier one.
type Conversation struct {
	ID    string
	owner string

	mu       sync.Mutex
	messages []deepseek.Message
	used     time.Time
}

// add appends a message.
func (c *Conversation) add(role, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = join(c.messages, role, text)
	if extra := len(c.messages) - maxMessages; extra > 0 {
		c.messages = append([]deepseek.Message(nil), c.messages[extra:]...)
	}
	c.used = time.Now()
}

// join adds a message. What the user says after a reply that was never heard
// joins what they said before it, so that the roles keep alternating.
func join(messages []deepseek.Message, role, text string) []deepseek.Message {
	if last := len(messages) - 1; role == "user" && last >= 0 && messages[last].Role == "user" {
		messages[last].Content += "\n" + text
		return messages
	}
	return append(messages, deepseek.Message{Role: role, Content: text})
}

// amendReply replaces the latest message if it is a reply; empty removes it.
func (c *Conversation) amendReply(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	last := len(c.messages) - 1
	if last < 0 || c.messages[last].Role != "assistant" {
		return
	}
	if text == "" {
		c.messages = c.messages[:last]
		return
	}
	c.messages[last].Content = text
}

// prompt is what the model gets to answer text, which is not added yet.
func (c *Conversation) prompt(system, text string) []deepseek.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	messages := append([]deepseek.Message{{Role: "system", Content: system}}, c.messages...)
	return join(messages, "user", text)
}

func (c *Conversation) touch() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.used = time.Now()
}

func (c *Conversation) lastUsed() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// Conversations keeps recent conversations in memory. They are gone after an
// hour without use, and after a restart.
type Conversations struct {
	mu   sync.Mutex
	byID map[string]*Conversation
}

// NewConversations returns an empty store.
func NewConversations() *Conversations {
	return &Conversations{byID: make(map[string]*Conversation)}
}

// Create starts a conversation for owner.
func (s *Conversations) Create(owner string) *Conversation {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	c := &Conversation{ID: NewID("conv"), owner: owner, used: time.Now()}
	s.byID[c.ID] = c
	return c
}

// Get returns owner's conversation, or nil if it is gone or someone else's.
func (s *Conversations) Get(id, owner string) *Conversation {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.byID[id]
	if c == nil || c.owner != owner || time.Since(c.lastUsed()) > conversationTTL {
		return nil
	}
	c.touch()
	return c
}

// prune drops expired conversations, and the oldest one when full.
func (s *Conversations) prune() {
	var oldest *Conversation
	for id, c := range s.byID {
		if time.Since(c.lastUsed()) > conversationTTL {
			delete(s.byID, id)
		} else if oldest == nil || c.lastUsed().Before(oldest.lastUsed()) {
			oldest = c
		}
	}
	if len(s.byID) >= maxConversations && oldest != nil {
		delete(s.byID, oldest.ID)
	}
}
