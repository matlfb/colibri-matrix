package connector

import (
	"slices"
	"testing"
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
