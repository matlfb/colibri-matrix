package connector

import (
	"slices"
	"strings"
	"testing"

	"maunium.net/go/mautrix/format"
)

func TestPickChannels(t *testing.T) {
	chans := []*ChannelInfo{{Name: "general"}, {Name: "ZelkTV"}, {Name: "Dear Diary,"}, {Name: "General", Type: "voice"}}
	cases := map[string][]int{
		"general zelktv dear diary,": {1, 2, 3},
		"Dear Diary":                 {3},
		"1 3-4":                      {1, 3, 4},
		"zelktv, 4":                  {2, 4},
	}
	for in, want := range cases {
		got, err := pickChannels(splitArgs(in), chans)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: got %v %v, want %v", in, got, err, want)
		}
	}
	if _, err := pickChannels([]string{"nope"}, chans); err == nil {
		t.Error("unknown name accepted")
	}
}

func splitArgs(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == ' ' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
		} else {
			cur += string(r)
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func TestBridgedGhostIDs(t *testing.T) {
	p := &Profile{DID: "did:plc:abc"}
	p.Bridge = &struct {
		Registration string `json:"registration"`
		Platform     string `json:"platform"`
		RemoteID     string `json:"remoteId"`
	}{Platform: "Discord", RemoteID: "1234"}
	id := authorUserID(p)
	if id != "plc-abc=discord=1234" || parseUserID(id) != "did:plc:abc" || !isBridgedGhost(id) {
		t.Fatalf("got %q / %q", id, parseUserID(id))
	}
	if parseUserID(makeUserID("did:web:example.com")) != "did:web:example.com" || isBridgedGhost(makeUserID("did:plc:x")) {
		t.Fatal("plain ghost broken")
	}
}

func TestCustomEmojiMarkdown(t *testing.T) {
	md := emojiLinkRe.ReplaceAllString("hi [:blob:](colibri-emoji:at://did:plc:x/social.colibri.beta.emoji/abc) !", `![:blob:](mxc://example.org/abc "Emoji: blob")`)
	content := format.RenderMarkdownCustom(md, markdownRenderer)
	if !strings.Contains(content.FormattedBody, `data-mx-emoticon`) || !strings.Contains(content.FormattedBody, `src="mxc://example.org/abc"`) {
		t.Fatalf("no inline emoji: %q", content.FormattedBody)
	}
	if content.Body != "hi :blob: !" {
		t.Fatalf("body %q", content.Body)
	}
}
