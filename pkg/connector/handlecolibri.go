package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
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
	RKey        string     `json:"rkey"`
	URI         string     `json:"uri"`
	Channel     string     `json:"channel"`
	Space       string     `json:"space"`
	Author      *Profile   `json:"author"`
	Markdown    string     `json:"markdown"`
	Text        string     `json:"text"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   *time.Time `json:"updatedAt"`
	Placement   string     `json:"placement"`
	Parent      *RecordRef `json:"parent"`
	Forward     *struct {
		Markdown string `json:"markdown"`
	} `json:"forward"`
	Attachments []Attachment `json:"attachments"`
	Reactions   []struct {
		Emoji    string   `json:"emoji"`
		Reactors []string `json:"reactors"`
	} `json:"reactions"`
	Hidden   bool `json:"hidden"`
	CaughtUp bool `json:"caughtUp"`
}

type ColibriReaction struct {
	Channel string `json:"channel"`
	Space   string `json:"space"`
	RKey    string `json:"rkey"`
	Author  string `json:"author"`
	Emoji   string `json:"emoji"`
	Actor   string `json:"actor"`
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
		cl.UserLogin.QueueRemoteEvent(&simplevent.Reaction{
			EventMeta: simplevent.EventMeta{
				Type:      typ,
				PortalKey: cl.portalKey(channelPortalID(r.Channel)),
				Sender:    cl.makeSender(r.Actor),
				Timestamp: time.Now(),
			},
			TargetMessage: makeMessageID(r.Channel, r.RKey),
			EmojiID:       networkid.EmojiID(r.Emoji),
			Emoji:         r.Emoji,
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
			Sender:    cl.makeSender(msg.Author.DID),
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

// markdownContent turns Colibri's Markdown into a Matrix text event.
func markdownContent(md string) *event.MessageEventContent {
	content := format.RenderMarkdown(md, true, false)
	if spoilerRe.MatchString(md) {
		if content.FormattedBody == "" {
			content.Format = event.FormatHTML
			content.FormattedBody = strings.ReplaceAll(html.EscapeString(content.Body), "\n", "<br>")
		}
		content.FormattedBody = spoilerRe.ReplaceAllString(content.FormattedBody, `<span data-mx-spoiler>$1</span>`)
	}
	return &content
}

func (cl *ColibriClient) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *ColibriMessage) (*bridgev2.ConvertedMessage, error) {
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
	if text != "" {
		content := markdownContent(text)
		content.MsgType = event.MsgText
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
	content := markdownContent(msg.Markdown)
	content.MsgType = event.MsgText
	return &bridgev2.ConvertedEdit{
		ModifiedParts: []*bridgev2.ConvertedEditPart{{
			Part:    existing[0],
			Type:    event.EventMessage,
			Content: content,
		}},
	}, nil
}
