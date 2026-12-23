package connector

import (
	"context"
	"os"
	"testing"
)

func TestGIFLink(t *testing.T) {
	const k = "https://static.klipy.com/ii/a/b/c.gif"
	for in, want := range map[string]string{
		k: k, " " + k + "\n": k, "<" + k + ">": k, "[" + k + "](" + k + ")": k,
		"https://tenor.com/view/x-gif-1":  "https://tenor.com/view/x-gif-1",
		"look " + k:                       "",
		k + " " + k:                       "",
		"https://example.com/a.gif":       "",
		"https://eviltenor.com/a.gif":     "",
		"https://tenor.com.example.com/a": "",
		"https://tenor.com:8080/a":        "",
		"https://tenor.com@example.com/a": "",
		"http://static.klipy.com/a.gif":   "",
		"that's no good":                  "",
	} {
		if got := gifLink(in); got != want {
			t.Errorf("gifLink(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPageGIF(t *testing.T) {
	page := `<meta property="og:image:width" content="4"><meta class="dynamic" property="og:image" content="https://media1.tenor.com/m/a/b.gif?x=1&amp;y=2">`
	if got := pageGIF([]byte(page)); got != "https://media1.tenor.com/m/a/b.gif?x=1&y=2" {
		t.Errorf("got %q", got)
	}
}

func TestAnimation(t *testing.T) {
	still := []byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x03\x00\x00\x01\x00\x00")
	if mime, _, _ := animation(still); mime != "" {
		t.Errorf("still WebP seen as %q", mime)
	}
	still[20] = 2
	if mime, w, h := animation(still); mime != "image/webp" || w != 4 || h != 2 {
		t.Errorf("animated WebP: %q %d %d", mime, w, h)
	}
	if mime, _, _ := animation([]byte("<!DOCTYPE html><html></html>")); mime != "" {
		t.Errorf("page seen as %q", mime)
	}
}

// COLIBRI_LIVE_GIF=<link> checks a real link.
func TestLiveGIF(t *testing.T) {
	link := os.Getenv("COLIBRI_LIVE_GIF")
	if link == "" {
		t.Skip()
	}
	data, err := gifGet(context.Background(), link, maxGIFSize)
	if err != nil {
		t.Fatal(err)
	}
	mime, w, h := animation(data)
	if mime == "" {
		page := pageGIF(data)
		t.Log("page →", page)
		if data, err = gifGet(context.Background(), page, maxGIFSize); err != nil {
			t.Fatal(err)
		}
		mime, w, h = animation(data)
	}
	t.Log(mime, w, h, len(data))
	if mime == "" {
		t.Fatal("not an animation")
	}
}
