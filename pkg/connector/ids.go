package connector

import (
	"slices"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

// Portal IDs: "space/<community DID>" for a Space, the channel's `at:space/...` reference for a
// channel. Portals are shared between the users of the bridge (no receiver), like Discord's.

const spacePrefix = "space/"

func spacePortalID(spaceDID string) networkid.PortalID {
	return networkid.PortalID(spacePrefix + spaceDID)
}

func channelPortalID(ref string) networkid.PortalID {
	return networkid.PortalID(ref)
}

// portalKey gives the portal key for this user. With split_portals (Beeper's default) every user
// has their own rooms, so the key carries the login as receiver.
func (cl *ColibriClient) portalKey(id networkid.PortalID) networkid.PortalKey {
	key := networkid.PortalKey{ID: id}
	if cl.Main.Bridge.Config.SplitPortals {
		key.Receiver = cl.UserLogin.ID
	}
	return key
}

func isSpacePortal(id networkid.PortalID) bool {
	return strings.HasPrefix(string(id), spacePrefix)
}

func spaceDIDOf(id networkid.PortalID) string {
	return strings.TrimPrefix(string(id), spacePrefix)
}

// Message IDs: "<channel ref>|<record key>". A record key is a TID from the author's own repo;
// with the channel it is unique in practice, and delete events only carry the record key.
func makeMessageID(channel, rkey string) networkid.MessageID {
	return networkid.MessageID(channel + "|" + rkey)
}

func parseMessageID(id networkid.MessageID) (channel, rkey string) {
	i := strings.LastIndexByte(string(id), '|')
	if i < 0 {
		return "", string(id)
	}
	return string(id)[:i], string(id)[i+1:]
}

// Ghost IDs are the DID with its colons made safe for Matrix localparts: did:plc:abc → plc-abc.
// People bridged in from another service (Discord…) all post through the community's DID, so
// they get their own ghost: <community ghost>=<platform>=<remote id>, e.g. plc-abc=discord=1234.
func makeUserID(did string) networkid.UserID {
	return networkid.UserID(strings.Replace(strings.TrimPrefix(did, "did:"), ":", "-", 1))
}

func localpartSafe(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' || r == '/' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// authorUserID is the ghost of a message's author, bridged people included.
func authorUserID(p *Profile) networkid.UserID {
	if p.Bridge != nil && p.Bridge.RemoteID != "" {
		return networkid.UserID(string(makeUserID(p.DID)) + "=" + localpartSafe(p.Bridge.Platform) + "=" + localpartSafe(p.Bridge.RemoteID))
	}
	return makeUserID(p.DID)
}

// parseUserID gives the DID a ghost posts as (the community's, for bridged people).
func parseUserID(id networkid.UserID) string {
	base, _, _ := strings.Cut(string(id), "=")
	method, rest, ok := strings.Cut(base, "-")
	if !ok {
		return ""
	}
	return "did:" + method + ":" + rest
}

func isBridgedGhost(id networkid.UserID) bool {
	return strings.Contains(string(id), "=")
}

func (cl *ColibriClient) makeSender(did string) bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    did == cl.DID,
		SenderLogin: makeUserLoginID(did),
		Sender:      makeUserID(did),
	}
}

// authorSender is the sender of a message, bridged people included.
func (cl *ColibriClient) authorSender(p *Profile) bridgev2.EventSender {
	if p == nil {
		return bridgev2.EventSender{}
	}
	if p.Bridge != nil && p.Bridge.RemoteID != "" {
		return bridgev2.EventSender{Sender: authorUserID(p)}
	}
	return cl.makeSender(p.DID)
}

// ---------- database metadata ----------

func (c *ColibriConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal:    func() any { return &PortalMetadata{} },
		Ghost:     nil,
		Message:   func() any { return &MessageMetadata{} },
		Reaction:  nil,
		UserLogin: func() any { return &UserLoginMetadata{} },
	}
}

// SpaceSelection says which channels of a Space a user brings into Matrix.
type SpaceSelection struct {
	// Every channel, including the ones made later.
	All      bool     `json:"all,omitempty"`
	Channels []string `json:"channels,omitempty"`
	// Channels the user removed while All was set.
	Excluded []string `json:"excluded,omitempty"`
	Name     string   `json:"name,omitempty"`
}

func (s *SpaceSelection) Has(channel string) bool {
	if s == nil {
		return false
	}
	if s.All {
		return !slices.Contains(s.Excluded, channel)
	}
	return slices.Contains(s.Channels, channel)
}

type UserLoginMetadata struct {
	Handle string                     `json:"handle,omitempty"`
	Spaces map[string]*SpaceSelection `json:"spaces,omitempty"`
}

type PortalMetadata struct {
	Space string `json:"space,omitempty"`
}

type MessageMetadata struct {
	// Where the message sits in its channel (a TID), for read positions.
	Placement string `json:"placement,omitempty"`
	// The link this message was, when it was bridged as the GIF behind it.
	GIF string `json:"gif,omitempty"`
}
