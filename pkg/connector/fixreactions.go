package connector

import (
	"context"
	"strings"
	"sync"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

var fixReactionsOnce sync.Once

// fixStaleReactions redoes the custom emoji reactions bridged as their name (":wlfblep:") while
// their image couldn't be looked up: each one is sent again with the image, then the old one is
// redacted. Runs once per start; there is nothing to do once they are all fixed.
func (cl *ColibriClient) fixStaleReactions(ctx context.Context) {
	fixReactionsOnce.Do(func() { cl.doFixStaleReactions(ctx) })
}

func (cl *ColibriClient) doFixStaleReactions(ctx context.Context) {
	log := zerolog.Ctx(ctx).With().Str("action", "fix stale reactions").Logger()
	ctx = log.WithContext(ctx)
	br := cl.Main.Bridge
	rows, err := br.DB.Query(ctx, `SELECT room_id, room_receiver, message_id, message_part_id, sender_id, emoji_id
		FROM reaction WHERE bridge_id=$1 AND room_receiver=$2 AND emoji_id LIKE 'at://%' AND emoji NOT LIKE 'mxc://%'`,
		br.ID, cl.UserLogin.ID)
	if err != nil {
		log.Err(err).Msg("Failed to list reactions")
		return
	}
	type stale struct {
		room                       networkid.PortalKey
		msg, part, sender, emojiID string
	}
	var list []stale
	for rows.Next() {
		var s stale
		if err := rows.Scan(&s.room.ID, &s.room.Receiver, &s.msg, &s.part, &s.sender, &s.emojiID); err != nil {
			log.Err(err).Msg("Failed to read a reaction")
			continue
		}
		list = append(list, s)
	}
	_ = rows.Close()
	if len(list) == 0 {
		return
	}
	uris := make([]string, 0, len(list))
	for _, s := range list {
		uris = append(uris, s.emojiID)
	}
	var emojis map[string]EmojiInfo
	if err := cl.call(ctx, "emojis", map[string]any{"did": cl.DID, "uris": uris}, &emojis); err != nil {
		log.Err(err).Msg("Failed to look up the custom emoji")
		return
	}
	fixed := 0
	for _, s := range list {
		if cl.fixReaction(ctx, s.room, networkid.MessageID(s.msg), networkid.PartID(s.part), networkid.UserID(s.sender), s.emojiID, emojis) {
			fixed++
		}
	}
	log.Info().Int("stale", len(list)).Int("fixed", fixed).Msg("Redid custom emoji reactions")
}

func (cl *ColibriClient) fixReaction(ctx context.Context, room networkid.PortalKey, msgID networkid.MessageID, partID networkid.PartID, sender networkid.UserID, emojiID string, emojis map[string]EmojiInfo) bool {
	log := zerolog.Ctx(ctx).With().Str("emoji_id", emojiID).Str("message_id", string(msgID)).Logger()
	br := cl.Main.Bridge
	old, err := br.DB.Reaction.GetByID(ctx, room.Receiver, msgID, partID, sender, networkid.EmojiID(emojiID))
	if err != nil || old == nil {
		return false
	}
	_, key, extra := cl.reactionEmoji(ctx, "", emojiID, emojis)
	if !strings.HasPrefix(key, "mxc://") {
		return false
	}
	portal, err := br.GetExistingPortalByKey(ctx, room)
	if err != nil || portal == nil || portal.MXID == "" {
		return false
	}
	target, err := br.DB.Message.GetPartByID(ctx, room.Receiver, msgID, partID)
	if err != nil || target == nil {
		return false
	}
	intent := cl.reactionIntent(ctx, old)
	if intent == nil {
		log.Debug().Str("sender", string(old.SenderMXID)).Msg("No intent for the reaction's sender")
		return false
	}
	resp, err := intent.SendMessage(ctx, portal.MXID, event.EventReaction, &event.Content{
		Parsed: &event.ReactionEventContent{RelatesTo: event.RelatesTo{Type: event.RelAnnotation, EventID: target.MXID, Key: key}},
		Raw:    extra,
	}, &bridgev2.MatrixSendExtra{Timestamp: old.Timestamp})
	if err != nil {
		log.Err(err).Msg("Failed to send the new reaction")
		return false
	}
	if old.MXID != "" {
		if _, err := intent.SendMessage(ctx, portal.MXID, event.EventRedaction, &event.Content{
			Parsed: &event.RedactionEventContent{Redacts: old.MXID},
		}, nil); err != nil {
			log.Warn().Err(err).Msg("Failed to redact the old reaction")
		}
	}
	old.MXID = resp.EventID
	old.Emoji = key
	if err := br.DB.Reaction.Upsert(ctx, old); err != nil {
		log.Err(err).Msg("Failed to save the new reaction")
	}
	return true
}

// reactionIntent: who sent the reaction, as a ghost or as the user's own double puppet.
func (cl *ColibriClient) reactionIntent(ctx context.Context, r *database.Reaction) bridgev2.MatrixAPI {
	br := cl.Main.Bridge
	if r.SenderID == makeUserID(cl.DID) {
		if dp := cl.UserLogin.User.DoublePuppet(ctx); dp != nil {
			return dp
		}
	}
	if r.SenderMXID != "" {
		if ghost, err := br.GetGhostByMXID(ctx, r.SenderMXID); err == nil && ghost != nil {
			return ghost.Intent
		}
	}
	if ghost, err := br.GetGhostByID(ctx, r.SenderID); err == nil && ghost != nil {
		return ghost.Intent
	}
	return nil
}
