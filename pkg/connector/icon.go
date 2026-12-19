package connector

import (
	"context"
	_ "embed"

	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/id"
)

// The Colibri logo (from colibri.social's favicon, MIT licensed like Colibri), used as the
// network icon and the bridge bot's avatar.
//
//go:embed icon.png
var iconPNG []byte

const (
	kvIconMXC       database.Key = "colibri_icon_mxc_v1"
	kvBotAvatarDone database.Key = "colibri_bot_avatar_v1"
)

// ensureIcon uploads the icon once and gives the bot that avatar once (an avatar set in the
// config, or later by hand, is left alone afterwards).
func (c *ColibriConnector) ensureIcon(ctx context.Context) {
	log := c.Bridge.Log.With().Str("action", "colibri icon").Logger()
	mxc := c.Bridge.DB.KV.Get(ctx, kvIconMXC)
	if mxc == "" {
		url, _, err := c.Bridge.Bot.UploadMedia(ctx, "", iconPNG, "colibri.png", "image/png")
		if err != nil {
			log.Warn().Err(err).Msg("Failed to upload the Colibri icon")
			return
		}
		mxc = string(url)
		c.Bridge.DB.KV.Set(ctx, kvIconMXC, mxc)
	}
	c.icon = id.ContentURIString(mxc)
	if c.Bridge.DB.KV.Get(ctx, kvBotAvatarDone) == "" {
		if err := c.Bridge.Bot.SetAvatarURL(ctx, c.icon); err != nil {
			log.Warn().Err(err).Msg("Failed to set the bot avatar")
			return
		}
		c.Bridge.DB.KV.Set(ctx, kvBotAvatarDone, "1")
	}
}
