package voice

import "unicode"

// emotionPrompt asks for the emoji that becomes response.emotion.
const emotionPrompt = `Start every reply with exactly one emoji that shows how you feel, chosen from:
🙂 😆 🥰 😘 😉 😎 😏 😌 😋 😜 🤔 😴 😳 😕 😮 😱 😢 😭 😠 😐
Use no other emoji. It is never read out loud.`

// emotions maps emoji to the 20 expressions the clients know. The table is the
// one character-ios uses (EmotionCues, MIT).
var emotions = func() map[rune]string {
	table := make(map[rune]string)
	for _, group := range [][2]string{
		{"😊🙂😄😃😀😁☺🤗✨🎉🥳", "happy"},
		{"😂🤣😆😹", "laughing"},
		{"🥰😍❤💕💖💗💞😻🫶", "loving"},
		{"😘😗😙😚", "kissy"},
		{"😉😜", "winking"},
		{"😎", "cool"},
		{"😏💪", "confident"},
		{"😌🍵", "relaxed"},
		{"😋🤤", "delicious"},
		{"🤪😛😝", "silly"},
		{"🤔🧐", "thinking"},
		{"😴😪🥱💤", "sleepy"},
		{"😳😅🙈", "embarrassed"},
		{"😕🤨😵", "confused"},
		{"😮😯😲", "surprised"},
		{"😱🤯", "shocked"},
		{"😢😞😔🥺☹🙁💔", "sad"},
		{"😭", "crying"},
		{"😠😡🤬💢", "angry"},
		{"😐😶", "neutral"},
	} {
		for _, emoji := range group[0] {
			table[emoji] = group[1]
		}
	}
	return table
}()

// leadingEmotion reads the emoji a reply opens with. ready is false while
// text holds nothing but spaces, so more is needed to tell.
func leadingEmotion(text string) (emotion, emoji string, ready bool) {
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		if emotion, ok := emotions[r]; ok {
			return emotion, string(r), true
		}
		return "", "", true
	}
	return "", "", false
}

// isEmoji covers pictographs and the marks that modify them.
func isEmoji(r rune) bool {
	switch {
	case r == 0xFE0F, r == 0x200D, r == 0x20E3:
		return true
	case r >= 0x2600 && r <= 0x27BF, r >= 0x2B00 && r <= 0x2BFF:
		return true
	case r >= 0x1F000 && r <= 0x1FAFF, r >= 0xE0020 && r <= 0xE007F:
		return true
	}
	return false
}
