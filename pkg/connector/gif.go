package connector

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"image/gif"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

// GIF pickers send a GIF as a bare link. A message that is only such a link is bridged as the
// GIF itself instead of a link preview.

const (
	maxGIFSize     = 20 << 20
	maxGIFPageSize = 2 << 20
)

// gifHosts are the only sites GIFs are downloaded from (and their subdomains): links come from
// anyone in a Space, so the bridge doesn't open arbitrary addresses.
var gifHosts = []string{"klipy.com", "tenor.com", "giphy.com"}

var soleLinkRe = regexp.MustCompile(`^(?:<(https://[^\s<>]+)>|\[[^\]]*\]\((https://[^\s()<>]+)\)|(https://[^\s<>]+))$`)

var (
	metaTagRe     = regexp.MustCompile(`(?i)<meta\s[^>]*>`)
	metaImageRe   = regexp.MustCompile(`(?i)property=["']og:image["']`)
	metaContentRe = regexp.MustCompile(`(?i)content=["']([^"']+)["']`)
)

func isGIFHost(u *url.URL) bool {
	if u.Scheme != "https" || u.Port() != "" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range gifHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// gifLink returns the GIF site link a message consists of, or "" if it's anything else.
func gifLink(markdown string) string {
	m := soleLinkRe.FindStringSubmatch(strings.TrimSpace(markdown))
	if m == nil {
		return ""
	}
	link := m[1] + m[2] + m[3]
	u, err := url.Parse(link)
	if err != nil || !isGIFHost(u) {
		return ""
	}
	return link
}

var gifClient = &http.Client{
	Timeout: 20 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !isGIFHost(req.URL) {
			return errors.New("redirected away from the GIF site")
		}
		return nil
	},
}

func gifGet(ctx context.Context, link string, limit int64) ([]byte, error) {
	u, err := url.Parse(link)
	if err != nil || !isGIFHost(u) {
		return nil, errors.New("not a GIF site")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; colibri-matrix)")
	resp, err := gifClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%d from %s", resp.StatusCode, u.Hostname())
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errors.New("too large")
	}
	return data, err
}

// pageGIF finds the GIF a page on a GIF site is about.
func pageGIF(page []byte) string {
	for _, tag := range metaTagRe.FindAll(page, -1) {
		if metaImageRe.Match(tag) {
			if m := metaContentRe.FindSubmatch(tag); m != nil {
				return html.UnescapeString(string(m[1]))
			}
		}
	}
	return ""
}

// animation tells what kind of animation data is and its size; mime is empty for anything else,
// still images included.
func animation(data []byte) (mime string, width, height int) {
	switch {
	case bytes.HasPrefix(data, []byte("GIF8")):
		if cfg, err := gif.DecodeConfig(bytes.NewReader(data)); err == nil {
			return "image/gif", cfg.Width, cfg.Height
		}
	case len(data) >= 30 && string(data[:4]) == "RIFF" && string(data[8:16]) == "WEBPVP8X" && data[20]&0x02 != 0:
		u24 := func(b []byte) int { return int(binary.LittleEndian.Uint16(b)) | int(b[2])<<16 }
		return "image/webp", u24(data[24:27]) + 1, u24(data[27:30]) + 1
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		return "video/mp4", 0, 0
	}
	return "", 0, 0
}

// convertGIF downloads the GIF behind a GIF site link and makes it an image (or looping video).
func (cl *ColibriClient) convertGIF(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, link string) (*bridgev2.ConvertedMessagePart, error) {
	data, err := gifGet(ctx, link, maxGIFSize)
	if err != nil {
		return nil, err
	}
	mime, width, height := animation(data)
	if mime == "" && len(data) <= maxGIFPageSize {
		if link = pageGIF(data); link == "" {
			return nil, errors.New("no GIF on the page")
		}
		if data, err = gifGet(ctx, link, maxGIFSize); err != nil {
			return nil, err
		}
		mime, width, height = animation(data)
	}
	if mime == "" {
		return nil, errors.New("not an animation")
	}
	name := "gif." + mime[strings.IndexByte(mime, '/')+1:]
	if u, err := url.Parse(link); err == nil && path.Ext(u.Path) != "" {
		name = path.Base(u.Path)
	}
	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, data, name, mime)
	if err != nil {
		return nil, err
	}
	content := &event.MessageEventContent{
		MsgType:  event.MsgImage,
		Body:     name,
		FileName: name,
		URL:      mxc,
		File:     file,
		Info:     &event.FileInfo{MimeType: mime, Size: len(data), Width: width, Height: height, MauGIF: true},
	}
	if mime == "video/mp4" {
		content.MsgType = event.MsgVideo
	} else {
		content.Info.IsAnimated = true
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}, nil
}
