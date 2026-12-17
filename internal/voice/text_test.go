package voice

import (
	"slices"
	"testing"
)

func TestSentenceSplitter(t *testing.T) {
	for name, test := range map[string]struct {
		in   []string
		want []string
	}{
		"waits for the space":      {[]string{"Giá là 3", ".5 triệu đồng.", " Rẻ quá nhỉ!"}, []string{"Giá là 3.5 triệu đồng.", "Rẻ quá nhỉ!"}},
		"joins short sentences":    {[]string{"Ừ! Mình cũng nghĩ thế. Còn bạn?"}, []string{"Ừ! Mình cũng nghĩ thế.", "Còn bạn?"}},
		"keeps abbreviations":      {[]string{"Mình đang ở TP. Hồ Chí Minh nè. Vui lắm."}, []string{"Mình đang ở TP. Hồ Chí Minh nè.", "Vui lắm."}},
		"closing quote":            {[]string{`Bạn ấy nói "đi thôi nào!" Rồi chạy mất.`}, []string{`Bạn ấy nói "đi thôi nào!"`, "Rồi chạy mất."}},
		"first clause breaks soon": {[]string{"Ngày xửa ngày xưa ở một khu rừng rất xa xôi, có một chú thỏ nhỏ"}, []string{"Ngày xửa ngày xưa ở một khu rừng rất xa xôi,", "có một chú thỏ nhỏ"}},
		"ellipsis":                 {[]string{"Để mình nghĩ xem", "..", ". Được rồi nhé."}, []string{"Để mình nghĩ xem...", "Được rồi nhé."}},
	} {
		var s sentenceSplitter
		var got []string
		for _, delta := range test.in {
			got = append(got, s.push(delta)...)
		}
		if rest := s.flush(); rest != "" {
			got = append(got, rest)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, test.want)
		}
	}
}

func TestSpeakable(t *testing.T) {
	for in, want := range map[string]string{
		"❤️ **Thương** bạn lắm 👍🏽!": "Thương bạn lắm !",
		"😆":        "",
		"...":      "",
		"Chào bạn": "Chào bạn",
	} {
		if got := speakable(in); got != want {
			t.Errorf("speakable(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLeadingEmotion(t *testing.T) {
	for in, want := range map[string]string{
		"☹️ Buồn ghê": "sad", "  ❤️": "loving", "Chào": "", "🦖 Grừ": "",
	} {
		emotion, _, ready := leadingEmotion(in)
		if emotion != want || !ready {
			t.Errorf("leadingEmotion(%q) = %q, %v", in, emotion, ready)
		}
	}
	if _, _, ready := leadingEmotion("  "); ready {
		t.Error("spaces alone decide nothing")
	}
	names := map[string]bool{}
	for _, name := range emotions {
		names[name] = true
	}
	if len(names) != 20 {
		t.Errorf("%d emotions, the clients know 20", len(names))
	}
}
