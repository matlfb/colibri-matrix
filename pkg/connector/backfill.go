package connector

import (
	"context"
	"slices"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

var _ bridgev2.BackfillingNetworkAPI = (*ColibriClient)(nil)

type historyPage struct {
	Messages []*ColibriMessage `json:"messages"`
	Cursor   *string           `json:"cursor"`
}

func (cl *ColibriClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if isSpacePortal(params.Portal.ID) {
		return &bridgev2.FetchMessagesResponse{}, nil
	}
	log := zerolog.Ctx(ctx)
	channel := string(params.Portal.ID)
	limit := min(max(params.Count, 1), 100)
	req := map[string]any{"channel": channel, "limit": limit}
	if !params.Forward && params.Cursor != "" {
		req["cursor"] = string(params.Cursor)
	}
	var page historyPage
	if err := cl.call(ctx, "history", req, &page); err != nil {
		return nil, err
	}
	// Newest first from Colibri; Matrix wants oldest first.
	slices.Reverse(page.Messages)
	var anchorPlacement string
	if params.AnchorMessage != nil {
		if m, ok := params.AnchorMessage.Metadata.(*MessageMetadata); ok {
			anchorPlacement = m.Placement
		}
	}
	out := make([]*bridgev2.BackfillMessage, 0, len(page.Messages))
	for _, msg := range page.Messages {
		if msg.Author == nil {
			continue
		}
		if anchorPlacement != "" {
			if params.Forward && msg.Placement <= anchorPlacement {
				continue
			} else if !params.Forward && msg.Placement >= anchorPlacement {
				continue
			}
		}
		cl.rememberProfile(msg.Author)
		converted, err := cl.convertMessage(ctx, params.Portal, params.Portal.Bridge.Bot, msg)
		if err != nil {
			log.Err(err).Str("rkey", msg.RKey).Msg("Failed to convert a message")
			continue
		}
		bm := &bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           cl.authorSender(msg.Author),
			ID:               makeMessageID(msg.Channel, msg.RKey),
			Timestamp:        msg.CreatedAt,
		}
		for _, r := range msg.Reactions {
			for _, actor := range r.Reactors {
				emojiID, emoji, extra := cl.reactionEmoji(ctx, r.Emoji, r.CustomEmoji, msg.Emojis)
				bm.Reactions = append(bm.Reactions, &bridgev2.BackfillReaction{
					Sender:       cl.makeSender(actor),
					EmojiID:      emojiID,
					Emoji:        emoji,
					ExtraContent: extra,
				})
			}
		}
		out = append(out, bm)
	}
	cursor := ""
	if page.Cursor != nil {
		cursor = *page.Cursor
	}
	return &bridgev2.FetchMessagesResponse{
		Messages: out,
		Cursor:   networkid.PaginationCursor(cursor),
		HasMore:  cursor != "" && !params.Forward,
		Forward:  params.Forward,
	}, nil
}
