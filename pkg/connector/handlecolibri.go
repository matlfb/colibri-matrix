package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/yuin/goldmark"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/format/mdext"
	"maunium.net/go/mautrix/id"
)

type Attachment struct {
	URL      string `json:"url"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	Size     int    `json:"size"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Spoiler  bool   `json:"spoiler"`
	Alt      string `json:"alt"`
}

type RecordRef struct {
	RKey   string `json:"rkey"`
	Author string `json:"author"`
}

type ColibriMessage struct {
	RKey      string     `json:"rkey"`
	URI       string     `json:"uri"`
	Channel   string     `json:"channel"`
	Space     string     `json:"space"`
	Author    *Profile   `json:"author"`
	Markdown  string     `json:"markdown"`
	Text      string     `json:"text"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt *time.Time `json:"updatedAt"`
	Placement string     `json:"placement"`
	Parent    *RecordRef `json:"parent"`
	Forward   *struct {
		Markdown string `json:"markdown"`
	} `json:"forward"`
	Attachments []Attachment `json:"attachments"`
	Reactions   []struct {
		Emoji       string   `json:"emoji"`
		CustomEmoji string   `json:"customEmoji"`
		Reactors    []string `json:"reactors"`
	} `json:"reactions"`
	Embeds   []LinkEmbed          `json:"embeds"`
	Emojis   map[string]EmojiInfo `json:"emojis"`
	Hidden   bool                 `json:"hidden"`
	CaughtUp bool                 `json:"caughtUp"`
}

// LinkEmbed is a link preview Colibri made for a message.
type LinkEmbed struct {
	URI         string `json:"uri"`
	Title       string `json:"title"`
	Description string `json:"description"`
	SiteName    string `json:"siteName"`
	Image       *struct {
		URL    string `json:"url"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	} `json:"image"`
}

type ColibriReaction struct {
	Channel     string               `json:"channel"`
	Space       string               `json:"space"`
	RKey        string               `json:"rkey"`
	Author      string               `json:"author"`
	Emoji       string               `json:"emoji"`
	CustomEmoji string               `json:"customEmoji"`
	Emojis      map[string]EmojiInfo `json:"emojis"`
	Actor       string               `json:"actor"`
}

// EmojiInfo is a Colibri custom emoji: its name and image.
type EmojiInfo struct {
	Name     string `json:"name"`
	Image    string `json:"image"`
	MimeType string `json:"mimeType"`
}

type ColibriDelete struct {
	Channel string `json:"channel"`
	Space   string `json:"space"`
	RKey    string `json:"rkey"`
}

func (cl *ColibriClient) handleEvent(name string, data json.RawMessage) {
	log := cl.UserLogin.Log.With().Str("colibri_event", name).Logger()
	ctx := log.WithContext(context.Background())
	switch name {
	case "message", "messageUpdate":
		var msg ColibriMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			log.Err(err).Msg("Bad message event")
			return
		}
		if !cl.isSelected(msg.Space, msg.Channel) {
			return
		}
		cl.rememberProfile(msg.Author)
		cl.queueMessage(ctx, &msg, name == "messageUpdate")
	case "messageDelete":
		var del ColibriDelete
		if json.Unmarshal(data, &del) != nil || !cl.isSelected(del.Space, del.Channel) {
			return
		}
		cl.UserLogin.QueueRemoteEvent(&simplevent.MessageRemove{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventMessageRemove,
				PortalKey: cl.portalKey(channelPortalID(del.Channel)),
				Timestamp: time.Now(),
				Sender:    bridgev2.EventSender{},
			},
			TargetMessage: makeMessageID(del.Channel, del.RKey),
		})
	case "reactionAdd", "reactionRemove":
		var r ColibriReaction
		if json.Unmarshal(data, &r) != nil || !cl.isSelected(r.Space, r.Channel) {
			return
		}
		typ := bridgev2.RemoteEventReaction
		if name == "reactionRemove" {
			typ = bridgev2.RemoteEventReactionRemove
		}
		emojiID, emoji, extra := cl.reactionEmoji(ctx, r.Emoji, r.CustomEmoji, r.Emojis)
		cl.UserLogin.QueueRemoteEvent(&simplevent.Reaction{
			EventMeta: simplevent.EventMeta{
				Type:      typ,
				PortalKey: cl.portalKey(channelPortalID(r.Channel)),
				Sender:    cl.makeSender(r.Actor),
				Timestamp: time.Now(),
			},
			TargetMessage: makeMessageID(r.Channel, r.RKey),
			EmojiID:       emojiID,
			Emoji:         emoji,
			ExtraContent:  extra,
		})
	case "channelCreate", "channelUpdate":
		var ch ChannelInfo
		if json.Unmarshal(data, &ch) != nil {
			return
		}
		cl.rememberChannel(&ch)
		if name == "channelCreate" {
			if sel := cl.meta().Spaces[ch.Space]; sel != nil && sel.All && sel.Has(ch.Ref) {
				cl.queueChannel(ctx, &ch)
			}
			return
		}
		if !cl.isSelected(ch.Space, ch.Ref) {
			return
		}
		cl.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatResync,
				PortalKey: cl.portalKey(channelPortalID(ch.Ref)),
			},
			GetChatInfoFunc: cl.GetChatInfo,
		})
	case "channelDelete":
		var ch ChannelInfo
		if json.Unmarshal(data, &ch) != nil || !cl.isSelected(ch.Space, ch.Ref) {
			return
		}
		cl.UserLogin.QueueRemoteEvent(&simplevent.ChatDelete{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatDelete,
				PortalKey: cl.portalKey(channelPortalID(ch.Ref)),
				Sender:    cl.makeSender(cl.DID),
				Timestamp: time.Now(),
			},
		})
	case "memberJoin", "memberUpdate", "memberLeave":
		go cl.handleMemberEvent(ctx, name, data)
	case "spaceLeave":
		var d struct {
			Space string `json:"space"`
		}
		if json.Unmarshal(data, &d) != nil {
			return
		}
		meta := cl.meta()
		if sel := meta.Spaces[d.Space]; sel != nil {
			for _, ref := range sel.Channels {
				cl.leaveChannel(ctx, ref)
			}
			delete(meta.Spaces, d.Space)
			_ = cl.UserLogin.Save(ctx)
			cl.leaveSpace(ctx, d.Space)
		}
	case "status":
		var d struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(data, &d)
		switch d.Status {
		case "open":
			cl.connected.Store(true)
			cl.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		case "reconnecting", "unreachable":
			cl.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateTransientDisconnect, Error: status.BridgeStateErrorCode("colibri-" + d.Status)})
		}
	case "authFailure":
		cl.connected.Store(false)
		cl.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "colibri-session-ended",
			Message:    "Your Colibri sign-in ended. Sign in again.",
		})
	}
}

func (cl *ColibriClient) queueMessage(ctx context.Context, msg *ColibriMessage, edit bool) {
	evt := &simplevent.Message[*ColibriMessage]{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventMessage,
			PortalKey: cl.portalKey(channelPortalID(msg.Channel)),
			Sender:    cl.authorSender(msg.Author),
			Timestamp: msg.CreatedAt,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("channel", msg.Channel).Str("rkey", msg.RKey).Str("author", msg.Author.DID)
			},
			CreatePortal: true,
		},
		Data:               msg,
		ID:                 makeMessageID(msg.Channel, msg.RKey),
		ConvertMessageFunc: cl.convertMessage,
	}
	if edit {
		evt.Type = bridgev2.RemoteEventEdit
		evt.TargetMessage = evt.ID
		if msg.UpdatedAt != nil {
			evt.Timestamp = *msg.UpdatedAt
		}
		evt.ConvertEditFunc = cl.convertEdit
	}
	cl.UserLogin.QueueRemoteEvent(evt)
}

var spoilerRe = regexp.MustCompile(`\|\|(.+?)\|\|`)

// mentionRe finds the colibri-mention: links the sidecar puts where Colibri has a mention.
var mentionRe = regexp.MustCompile(`\]\(colibri-mention:([^)\s]+)\)`)

// mentionTarget gives the Matrix user a colibri-mention: address points to: the user's own
// account for their DID, otherwise the ghost (bridged people: <space DID>=<platform>=<id>).
func (cl *ColibriClient) mentionTarget(addr string) id.UserID {
	parts := strings.SplitN(addr, "=", 3)
	if len(parts) == 3 {
		platform, _ := url.PathUnescape(parts[1])
		remote, _ := url.PathUnescape(parts[2])
		uid := networkid.UserID(string(makeUserID(parts[0])) + "=" + localpartSafe(platform) + "=" + localpartSafe(remote))
		return cl.Main.Bridge.Matrix.FormatGhostMXID(uid)
	}
	if parts[0] == string(cl.UserLogin.ID) {
		return cl.UserLogin.UserMXID
	}
	return cl.Main.Bridge.Matrix.FormatGhostMXID(makeUserID(parts[0]))
}

// emojiLinkRe finds the colibri-emoji: links the sidecar puts where Colibri has a custom emoji.
var emojiLinkRe = regexp.MustCompile(`\[([^\]]*)\]\(colibri-emoji:([^)\s]+)\)`)

// markdownRenderer is mautrix's Markdown renderer plus custom emoji images.
var markdownRenderer = goldmark.New(format.Extensions, format.HTMLOptions, goldmark.WithExtensions(mdext.EscapeHTML, mdext.CustomEmoji))

// Custom emoji images already on Matrix, by image URL. They are uploaded once, unencrypted, so
// every room can show them inline.
var emojiMXC sync.Map

func (cl *ColibriClient) emojiImage(ctx context.Context, e EmojiInfo) id.ContentURIString {
	if e.Image == "" {
		return ""
	}
	if v, ok := emojiMXC.Load(e.Image); ok {
		return v.(id.ContentURIString)
	}
	data, mime, err := cl.fetch(ctx, e.Image)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Str("emoji", e.Name).Msg("Couldn't fetch a custom emoji")
		return ""
	}
	if e.MimeType != "" {
		mime = e.MimeType
	}
	mxc, _, err := cl.Main.Bridge.Bot.UploadMedia(ctx, "", data, e.Name, mime)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Str("emoji", e.Name).Msg("Couldn't upload a custom emoji")
		return ""
	}
	emojiMXC.Store(e.Image, mxc)
	return mxc
}

func shortcode(name string) string {
	return ":" + strings.Trim(name, ":") + ":"
}

// reactionEmoji gives a Colibri reaction's Matrix form: a custom emoji is its image, with its
// shortcode, and keeps its URI as ID so a removal finds it.
func (cl *ColibriClient) reactionEmoji(ctx context.Context, emoji, custom string, emojis map[string]EmojiInfo) (networkid.EmojiID, string, map[string]any) {
	if custom == "" {
		return networkid.EmojiID(emoji), emoji, nil
	}
	e, ok := emojis[custom]
	if !ok {
		return networkid.EmojiID(custom), emoji, nil
	}
	if mxc := cl.emojiImage(ctx, e); mxc != "" {
		return networkid.EmojiID(custom), string(mxc), map[string]any{"com.beeper.reaction.shortcode": shortcode(e.Name)}
	}
	return networkid.EmojiID(custom), shortcode(e.Name), nil
}

// markdownContent turns Colibri's Markdown into a Matrix text event, mentions as pills and custom
// emoji as inline images.
func (cl *ColibriClient) markdownContent(ctx context.Context, md string, emojis map[string]EmojiInfo) *event.MessageEventContent {
	md = mentionRe.ReplaceAllStringFunc(md, func(m string) string {
		addr := mentionRe.FindStringSubmatch(m)[1]
		return "](" + cl.mentionTarget(addr).URI().MatrixToURL() + ")"
	})
	md = emojiLinkRe.ReplaceAllStringFunc(md, func(m string) string {
		sub := emojiLinkRe.FindStringSubmatch(m)
		e, ok := emojis[sub[2]]
		if !ok {
			return sub[1]
		}
		if mxc := cl.emojiImage(ctx, e); mxc != "" {
			name := strings.Trim(e.Name, ":")
			return fmt.Sprintf("![%s](%s \"Emoji: %s\")", shortcode(name), mxc, name)
		}
		return shortcode(e.Name)
	})
	content := format.RenderMarkdownCustom(md, markdownRenderer)
	if spoilerRe.MatchString(md) {
		if content.FormattedBody == "" {
			content.Format = event.FormatHTML
			content.FormattedBody = strings.ReplaceAll(html.EscapeString(content.Body), "\n", "<br>")
		}
		content.FormattedBody = spoilerRe.ReplaceAllString(content.FormattedBody, `<span data-mx-spoiler>$1</span>`)
	}
	if content.Mentions == nil {
		content.Mentions = &event.Mentions{}
	}
	return &content
}

// linkPreviews turns Colibri's link previews into Beeper's bundled ones, images uploaded.
func (cl *ColibriClient) linkPreviews(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, embeds []LinkEmbed) []*event.BeeperLinkPreview {
	var out []*event.BeeperLinkPreview
	for _, e := range embeds {
		if e.URI == "" || (e.Title == "" && e.Description == "" && e.Image == nil) {
			continue
		}
		p := &event.BeeperLinkPreview{
			MatchedURL: e.URI,
			LinkPreview: event.LinkPreview{
				CanonicalURL: e.URI,
				Title:        e.Title,
				Description:  e.Description,
				SiteName:     e.SiteName,
			},
		}
		if e.Image != nil && e.Image.URL != "" {
			if data, mime, err := cl.fetch(ctx, e.Image.URL); err != nil {
				zerolog.Ctx(ctx).Debug().Err(err).Str("url", e.Image.URL).Msg("No image for a link preview")
			} else if mxc, file, err := intent.UploadMedia(ctx, portal.MXID, data, "preview", mime); err == nil {
				p.ImageType = mime
				p.ImageSize = event.IntOrString(len(data))
				p.ImageWidth = event.IntOrString(e.Image.Width)
				p.ImageHeight = event.IntOrString(e.Image.Height)
				if file != nil {
					p.ImageEncryption = file
				} else {
					p.ImageURL = mxc
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// Ghosts known to be in a room, as "<room>|<ghost>", since this process started.
var ghostInRoom sync.Map

// ensureMember makes a message's author an actual member of the room, with their name and
// avatar. History filled in by backfill leaves its authors marked as gone while the bridge
// still thinks they are in, so their next messages would come from a non-member and Beeper's
// notifications would show the raw ID instead of the name.
func (cl *ColibriClient) ensureMember(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, author *Profile) {
	if portal.MXID == "" || author == nil || intent == cl.Main.Bridge.Bot || author.DID == cl.DID {
		return
	}
	ghost, err := cl.Main.Bridge.GetGhostByID(ctx, authorUserID(author))
	if err != nil || ghost == nil {
		return
	}
	mxid := ghost.Intent.GetMXID()
	key := string(portal.MXID) + "|" + string(mxid)
	if _, ok := ghostInRoom.Load(key); ok {
		return
	}
	if ghost.Name == "" {
		ghost.UpdateInfo(ctx, cl.userInfo(author))
	}
	// Ask the server, not the bridge's state store (which is what's wrong after backfill): a
	// join sent again to someone already in the room shows as "joined" in Beeper.
	current, known := cl.serverMembership(ctx, portal.MXID, mxid)
	if !known {
		return
	}
	// Already in the room with a name: nothing to send. Joined without one (the bridge's own join,
	// e.g. for a reaction before any message): Beeper's notifications would show the raw ghost ID.
	if current.Membership == event.MembershipJoin && (current.Displayname != "" || ghost.Name == "") {
		ghostInRoom.Store(key, true)
		return
	}
	// Space members are put in the rooms at connection and when they join (see members.go): this
	// only catches up the others (people bridged in from another service, late rooms), quietly.
	var cur *event.MemberEventContent
	if current.Membership != "" {
		cur = &current
	}
	if err := cl.putMember(ctx, portal.MXID, ghost, cur, true); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Stringer("ghost", mxid).Msg("Couldn't make the author a member of the room")
	}
}

// serverMembership gives userID's member event in roomID as the homeserver has it (empty when
// there is none; known is false when it couldn't be asked).
func (cl *ColibriClient) serverMembership(ctx context.Context, roomID id.RoomID, userID id.UserID) (member event.MemberEventContent, known bool) {
	conn, ok := cl.Main.Bridge.Matrix.(*matrix.Connector)
	if !ok || conn.AS == nil {
		return member, false
	}
	err := conn.AS.BotClient().StateEvent(ctx, roomID, event.StateMember, string(userID), &member)
	if errors.Is(err, mautrix.MNotFound) {
		return event.MemberEventContent{}, true
	} else if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Stringer("user_id", userID).Msg("Couldn't get room membership")
		return member, false
	}
	return member, true
}

func (cl *ColibriClient) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *ColibriMessage) (*bridgev2.ConvertedMessage, error) {
	cl.ensureMember(ctx, portal, intent, msg.Author)
	out := &bridgev2.ConvertedMessage{}
	if msg.Parent != nil {
		out.ReplyTo = &networkid.MessageOptionalPartID{MessageID: makeMessageID(msg.Channel, msg.Parent.RKey)}
	}
	dbMeta := &MessageMetadata{Placement: msg.Placement}
	text := msg.Markdown
	if msg.Forward != nil {
		quoted := "> " + strings.ReplaceAll(msg.Forward.Markdown, "\n", "\n> ")
		text = strings.TrimSpace("*Forwarded*\n" + quoted + "\n\n" + text)
	}
	if msg.Hidden {
		text = "*Hidden by the Space's moderators*"
		msg.Attachments = nil
	}
	if link := gifLink(text); link != "" {
		if part, err := cl.convertGIF(ctx, portal, intent, link); err != nil {
			zerolog.Ctx(ctx).Debug().Err(err).Msg("Keeping a GIF as a link")
		} else {
			dbMeta.GIF = link
			part.DBMetadata = dbMeta
			out.Parts = append(out.Parts, part)
			text = ""
		}
	}
	if text != "" {
		content := cl.markdownContent(ctx, text, msg.Emojis)
		content.MsgType = event.MsgText
		if !msg.Hidden {
			content.BeeperLinkPreviews = cl.linkPreviews(ctx, portal, intent, msg.Embeds)
		}
		out.Parts = append(out.Parts, &bridgev2.ConvertedMessagePart{
			ID: "", Type: event.EventMessage, Content: content, DBMetadata: dbMeta,
		})
	}
	for i, att := range msg.Attachments {
		part, err := cl.convertAttachment(ctx, portal, intent, att)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("url", att.URL).Msg("Failed to bridge an attachment")
			part = &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    fmt.Sprintf("Couldn't bring over the file %s", att.Name),
			}}
		}
		part.ID = networkid.PartID(fmt.Sprintf("file%d", i))
		part.DBMetadata = dbMeta
		out.Parts = append(out.Parts, part)
	}
	if len(out.Parts) == 0 {
		out.Parts = append(out.Parts, &bridgev2.ConvertedMessagePart{Type: event.EventMessage, DBMetadata: dbMeta,
			Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: "Empty message"}})
	}
	// The first part carries the message ID without a suffix, so replies and reactions find it.
	out.Parts[0].ID = ""
	return out, nil
}

func (cl *ColibriClient) convertAttachment(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, att Attachment) (*bridgev2.ConvertedMessagePart, error) {
	data, mime, err := cl.fetch(ctx, att.URL)
	if err != nil {
		return nil, err
	}
	if att.MimeType != "" {
		mime = att.MimeType
	}
	name := att.Name
	if name == "" {
		name = "file"
	}
	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, data, name, mime)
	if err != nil {
		return nil, err
	}
	content := &event.MessageEventContent{
		Body:     name,
		FileName: name,
		URL:      mxc,
		File:     file,
		Info: &event.FileInfo{
			MimeType: mime,
			Size:     len(data),
			Width:    att.Width,
			Height:   att.Height,
		},
	}
	if att.Alt != "" {
		content.Body = att.Alt
	}
	switch {
	case strings.HasPrefix(mime, "image/"):
		content.MsgType = event.MsgImage
	case strings.HasPrefix(mime, "video/"):
		content.MsgType = event.MsgVideo
	case strings.HasPrefix(mime, "audio/"):
		content.MsgType = event.MsgAudio
	default:
		content.MsgType = event.MsgFile
	}
	extra := map[string]any{}
	if att.Spoiler {
		extra["town.robin.spoiler"] = ""
		extra["page.codeberg.everypizza.msc4193.spoiler"] = true
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content, Extra: extra}, nil
}

func (cl *ColibriClient) convertEdit(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, msg *ColibriMessage) (*bridgev2.ConvertedEdit, error) {
	if len(existing) == 0 {
		return nil, fmt.Errorf("no message to edit")
	}
	// Colibri updates a message when its link preview is ready: a GIF is already shown.
	if meta, ok := existing[0].Metadata.(*MessageMetadata); ok && meta.GIF != "" && meta.GIF == gifLink(msg.Markdown) {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	content := cl.markdownContent(ctx, msg.Markdown, msg.Emojis)
	content.MsgType = event.MsgText
	content.BeeperLinkPreviews = cl.linkPreviews(ctx, portal, intent, msg.Embeds)
	return &bridgev2.ConvertedEdit{
		ModifiedParts: []*bridgev2.ConvertedEditPart{{
			Part:    existing[0],
			Type:    event.EventMessage,
			Content: content,
		}},
	}, nil
}
