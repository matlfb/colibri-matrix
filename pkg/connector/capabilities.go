package connector

import (
	"context"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

func (c *ColibriConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{}
}

func (c *ColibriConnector) GetBridgeInfoVersion() (info, capabilities int) {
	return 1, 1
}

var fileFeatures = &event.FileFeatures{
	MimeTypes: map[string]event.CapabilitySupportLevel{"*/*": event.CapLevelFullySupported},
	Caption:   event.CapLevelFullySupported,
	MaxSize:   20 * 1024 * 1024,
}

var roomCaps = &event.RoomFeatures{
	ID: "social.colibri.matrix.capabilities.2026_12_19",
	Formatting: event.FormattingFeatureMap{
		event.FmtBold:          event.CapLevelFullySupported,
		event.FmtItalic:        event.CapLevelFullySupported,
		event.FmtUnderline:     event.CapLevelFullySupported,
		event.FmtStrikethrough: event.CapLevelFullySupported,
		event.FmtInlineCode:    event.CapLevelFullySupported,
		event.FmtCodeBlock:     event.CapLevelFullySupported,
		event.FmtBlockquote:    event.CapLevelFullySupported,
		event.FmtInlineLink:    event.CapLevelFullySupported,
		event.FmtSpoiler:       event.CapLevelFullySupported,
		event.FmtUnorderedList: event.CapLevelFullySupported,
		event.FmtOrderedList:   event.CapLevelFullySupported,
		event.FmtHeaders:       event.CapLevelFullySupported,
	},
	File: event.FileFeatureMap{
		event.MsgImage: fileFeatures,
		event.MsgVideo: fileFeatures,
		event.MsgAudio: fileFeatures,
		event.MsgFile:  fileFeatures,
	},
	MaxTextLength: 2048,
	Reply:         event.CapLevelFullySupported,
	Edit:          event.CapLevelFullySupported,
	Delete:        event.CapLevelFullySupported,
	Reaction:      event.CapLevelFullySupported,
	ReadReceipts:  true,
}

var spaceCaps = &event.RoomFeatures{ID: "social.colibri.matrix.space"}

func (cl *ColibriClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	if isSpacePortal(portal.ID) {
		return spaceCaps
	}
	return roomCaps
}
