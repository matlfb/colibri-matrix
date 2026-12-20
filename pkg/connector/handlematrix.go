package connector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
)

var (
	_ bridgev2.EditHandlingNetworkAPI        = (*ColibriClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*ColibriClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*ColibriClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*ColibriClient)(nil)
)

type sendFile struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
}

type sent struct {
	RKey   string `json:"rkey"`
	Author string `json:"author"`
}

// matrixToMarkdown turns a Matrix message body into the Markdown Colibri parses.
func matrixToMarkdown(content *event.MessageEventContent) string {
	if content.Format == event.FormatHTML && content.FormattedBody != "" {
		return format.HTMLToMarkdown(content.FormattedBody)
	}
	return content.Body
}

func (cl *ColibriClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if isSpacePortal(msg.Portal.ID) {
		return nil, fmt.Errorf("messages can't be sent to a Space, only to its channels")
	}
	channel := string(msg.Portal.ID)
	req := map[string]any{"channel": channel}
	var files []sendFile
	switch msg.Content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		md := matrixToMarkdown(msg.Content)
		if msg.Content.MsgType == event.MsgEmote {
			md = "*" + md + "*"
		}
		req["markdown"] = md
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile:
		data, err := cl.Main.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, msg.Content.File)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
		}
		dir := filepath.Join(cl.Main.Config.Sidecar.DataDir, "tmp")
		_ = os.MkdirAll(dir, 0o700)
		path := filepath.Join(dir, uuid.NewString())
		if err = os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
		path, _ = filepath.Abs(path)
		name := msg.Content.FileName
		if name == "" {
			name = msg.Content.Body
		}
		mime := ""
		if msg.Content.Info != nil {
			mime = msg.Content.Info.MimeType
		}
		files = append(files, sendFile{Path: path, Name: name, MimeType: mime})
		req["files"] = files
		// A caption, when the body isn't just the file name.
		if msg.Content.FileName != "" && msg.Content.Body != msg.Content.FileName {
			req["markdown"] = matrixToMarkdown(msg.Content)
		}
	default:
		return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, msg.Content.MsgType)
	}
	if msg.ReplyTo != nil {
		_, rkey := parseMessageID(msg.ReplyTo.ID)
		req["replyTo"] = map[string]string{"rkey": rkey, "author": parseUserID(msg.ReplyTo.SenderID)}
	}
	var res sent
	err := cl.call(ctx, "send", req, &res)
	for _, f := range files {
		_ = os.Remove(f.Path)
	}
	if err != nil {
		return nil, err
	}
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        makeMessageID(channel, res.RKey),
			SenderID:  makeUserID(cl.DID),
			Timestamp: time.Now(),
			Metadata:  &MessageMetadata{},
		},
	}, nil
}

func (cl *ColibriClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	channel, rkey := parseMessageID(msg.EditTarget.ID)
	if parseUserID(msg.EditTarget.SenderID) != cl.DID {
		return fmt.Errorf("only your own messages can be edited")
	}
	return cl.call(ctx, "edit", map[string]any{"channel": channel, "rkey": rkey, "markdown": matrixToMarkdown(msg.Content)}, nil)
}

func (cl *ColibriClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	channel, rkey := parseMessageID(msg.TargetMessage.ID)
	if parseUserID(msg.TargetMessage.SenderID) != cl.DID {
		return fmt.Errorf("only your own messages can be deleted")
	}
	return cl.call(ctx, "delete", map[string]any{"channel": channel, "rkey": rkey}, nil)
}

func (cl *ColibriClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	if key := msg.Content.RelatesTo.Key; strings.HasPrefix(key, "mxc://") {
		// A custom emoji: only one already on the message (clicking someone's reaction), whose
		// image is known. Beeper can't pick other custom emoji.
		emojiID := cl.customEmojiOnMessage(ctx, msg, key)
		if emojiID == "" {
			return bridgev2.MatrixReactionPreResponse{}, fmt.Errorf("this custom emoji can't be sent to Colibri")
		}
		return bridgev2.MatrixReactionPreResponse{
			SenderID: makeUserID(cl.DID),
			EmojiID:  emojiID,
			Emoji:    key,
		}, nil
	}
	return bridgev2.MatrixReactionPreResponse{
		SenderID:     makeUserID(cl.DID),
		EmojiID:      networkid.EmojiID(msg.Content.RelatesTo.Key),
		Emoji:        msg.Content.RelatesTo.Key,
		MaxReactions: 0,
	}, nil
}

func (cl *ColibriClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	channel, rkey := parseMessageID(msg.TargetMessage.ID)
	err := cl.call(ctx, "react", map[string]any{
		"channel": channel, "rkey": rkey, "author": parseUserID(msg.TargetMessage.SenderID), "emoji": reactionEmojiArg(msg.PreHandleResp),
	}, nil)
	if err != nil {
		return nil, err
	}
	return &database.Reaction{}, nil
}

func (cl *ColibriClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	target, err := cl.Main.Bridge.DB.Message.GetPartByID(ctx, msg.Portal.Receiver, msg.TargetReaction.MessageID, msg.TargetReaction.MessagePartID)
	author := ""
	if err == nil && target != nil {
		author = parseUserID(target.SenderID)
	}
	channel, rkey := parseMessageID(msg.TargetReaction.MessageID)
	return cl.call(ctx, "unreact", map[string]any{
		"channel": channel, "rkey": rkey, "author": author, "emoji": string(msg.TargetReaction.EmojiID),
	}, nil)
}

func (cl *ColibriClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if msg.ExactMessage == nil || isSpacePortal(msg.Portal.ID) {
		return nil
	}
	m, ok := msg.ExactMessage.Metadata.(*MessageMetadata)
	if !ok || m.Placement == "" {
		return nil
	}
	return cl.call(ctx, "markRead", map[string]any{"channel": string(msg.Portal.ID), "placement": m.Placement}, nil)
}

// reactionEmojiArg: what the sidecar's react takes, the Unicode emoji or a custom emoji's at-uri.
func reactionEmojiArg(pre *bridgev2.MatrixReactionPreResponse) string {
	if strings.HasPrefix(string(pre.EmojiID), "at://") {
		return string(pre.EmojiID)
	}
	return pre.Emoji
}

// customEmojiOnMessage finds the custom emoji (its at-uri) a reaction already on the target
// message shows with this image.
func (cl *ColibriClient) customEmojiOnMessage(ctx context.Context, msg *bridgev2.MatrixReaction, mxc string) networkid.EmojiID {
	if msg.TargetMessage == nil {
		return ""
	}
	reactions, err := cl.Main.Bridge.DB.Reaction.GetAllToMessage(ctx, msg.Portal.Receiver, msg.TargetMessage.ID)
	if err != nil {
		return ""
	}
	for _, r := range reactions {
		if r.Emoji == mxc && strings.HasPrefix(string(r.EmojiID), "at://") {
			return r.EmojiID
		}
	}
	return ""
}
