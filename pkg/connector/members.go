package connector

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Every member of a Space is in each of its bridged rooms, with their name and picture, so Beeper
// shows names (and notifications don't show raw ghost IDs). The members already there when a room
// is filled in join out of the timeline; someone who joins the Space later shows as invited and
// joined, under their name.

type memberEvent struct {
	Space   string   `json:"space"`
	DID     string   `json:"did"`
	Profile *Profile `json:"profile"`
}

// spaceRooms gives this user's existing rooms for the selected channels of a Space.
func (cl *ColibriClient) spaceRooms(ctx context.Context, space string) []*bridgev2.Portal {
	sel := cl.meta().Spaces[space]
	if sel == nil {
		return nil
	}
	chans, err := cl.fetchChannels(ctx, space)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("space", space).Msg("Failed to list channels for members")
		return nil
	}
	var out []*bridgev2.Portal
	for _, ch := range chans {
		if !sel.Has(ch.Ref) {
			continue
		}
		portal, err := cl.Main.Bridge.GetExistingPortalByKey(ctx, cl.portalKey(channelPortalID(ch.Ref)))
		if err == nil && portal != nil && portal.MXID != "" {
			out = append(out, portal)
		}
	}
	return out
}

// memberGhost gives the member's ghost with its profile up to date.
func (cl *ColibriClient) memberGhost(ctx context.Context, p *Profile) *bridgev2.Ghost {
	if p == nil || p.DID == "" || p.DID == cl.DID {
		return nil
	}
	cl.rememberProfile(p)
	ghost, err := cl.Main.Bridge.GetGhostByID(ctx, authorUserID(p))
	if err != nil || ghost == nil {
		return nil
	}
	ghost.UpdateInfo(ctx, cl.userInfo(p))
	return ghost
}

// putMember makes the ghost a member of the room with its name and picture: invited by the bridge
// bot, then joined (the rooms are invite-only), or only its member event renewed when it is
// already in with another name. hidden keeps it out of the timeline.
func (cl *ColibriClient) putMember(ctx context.Context, roomID id.RoomID, ghost *bridgev2.Ghost, current *event.MemberEventContent, hidden bool) error {
	mxid := ghost.Intent.GetMXID()
	content := func(m event.Membership) *event.Content {
		raw := map[string]any{}
		if hidden {
			raw["com.beeper.exclude_from_timeline"] = true
		}
		if m == event.MembershipInvite {
			raw["fi.mau.will_auto_accept"] = true
		}
		return &event.Content{Parsed: &event.MemberEventContent{Membership: m, Displayname: ghost.Name, AvatarURL: ghost.AvatarMXC}, Raw: raw}
	}
	if current == nil || current.Membership != event.MembershipJoin {
		if current == nil || current.Membership != event.MembershipInvite {
			if _, err := cl.Main.Bridge.Bot.SendState(ctx, roomID, event.StateMember, string(mxid), content(event.MembershipInvite), time.Time{}); err != nil {
				return err
			}
		}
	}
	_, err := ghost.Intent.SendState(ctx, roomID, event.StateMember, string(mxid), content(event.MembershipJoin), time.Time{})
	if err == nil {
		ghostInRoom.Store(string(roomID)+"|"+string(mxid), true)
	}
	return err
}

// syncMembers fills every bridged room with its Space's members (run at connection).
func (cl *ColibriClient) syncMembers(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	for space := range cl.meta().Spaces {
		rooms := cl.spaceRooms(ctx, space)
		if len(rooms) == 0 {
			continue
		}
		var members []*Profile
		if err := cl.call(ctx, "members", map[string]any{"space": space}, &members); err != nil {
			log.Err(err).Str("space", space).Msg("Failed to list Space members")
			continue
		}
		ghosts := make([]*bridgev2.Ghost, 0, len(members))
		for _, p := range members {
			if g := cl.memberGhost(ctx, p); g != nil {
				ghosts = append(ghosts, g)
			}
		}
		added, renamed, failed := 0, 0, 0
		for _, portal := range rooms {
			current, err := cl.Main.Bridge.Matrix.GetMembers(ctx, portal.MXID)
			if err != nil {
				log.Err(err).Stringer("room_id", portal.MXID).Msg("Failed to get room members")
				continue
			}
			for _, g := range ghosts {
				if ctx.Err() != nil {
					return
				}
				cur := current[g.Intent.GetMXID()]
				joined := cur != nil && cur.Membership == event.MembershipJoin
				if joined && cur.Displayname == g.Name && cur.AvatarURL == g.AvatarMXC {
					ghostInRoom.Store(string(portal.MXID)+"|"+string(g.Intent.GetMXID()), true)
					continue
				}
				if err := cl.putMember(ctx, portal.MXID, g, cur, true); err != nil {
					failed++
					log.Debug().Err(err).Stringer("room_id", portal.MXID).Stringer("ghost", g.Intent.GetMXID()).Msg("Failed to add Space member to room")
				} else if joined {
					renamed++
				} else {
					added++
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		log.Info().Str("space", space).Int("members", len(ghosts)).Int("rooms", len(rooms)).
			Int("added", added).Int("renamed", renamed).Int("failed", failed).Msg("Synced Space members")
	}
}

// handleMemberEvent follows the Space's members live: joins (shown in the timeline), new names or
// pictures (renewed out of the timeline), departures.
func (cl *ColibriClient) handleMemberEvent(ctx context.Context, name string, data json.RawMessage) {
	var d memberEvent
	if json.Unmarshal(data, &d) != nil || cl.meta().Spaces[d.Space] == nil {
		return
	}
	log := zerolog.Ctx(ctx)
	if name == "memberLeave" {
		if d.DID == "" || d.DID == cl.DID {
			return
		}
		ghost, err := cl.Main.Bridge.GetExistingGhostByID(ctx, makeUserID(d.DID))
		if err != nil || ghost == nil {
			return
		}
		for _, portal := range cl.spaceRooms(ctx, d.Space) {
			leave := &event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipLeave}}
			if _, err := ghost.Intent.SendState(ctx, portal.MXID, event.StateMember, string(ghost.Intent.GetMXID()), leave, time.Time{}); err != nil {
				log.Debug().Err(err).Stringer("room_id", portal.MXID).Msg("Failed to make a Space member leave")
			}
			ghostInRoom.Delete(string(portal.MXID) + "|" + string(ghost.Intent.GetMXID()))
		}
		return
	}
	ghost := cl.memberGhost(ctx, d.Profile)
	if ghost == nil {
		return
	}
	for _, portal := range cl.spaceRooms(ctx, d.Space) {
		cur, known := cl.serverMembership(ctx, portal.MXID, ghost.Intent.GetMXID())
		if !known {
			continue
		}
		joined := cur.Membership == event.MembershipJoin
		if joined && cur.Displayname == ghost.Name && cur.AvatarURL == ghost.AvatarMXC {
			continue
		}
		var current *event.MemberEventContent
		if cur.Membership != "" {
			current = &cur
		}
		if err := cl.putMember(ctx, portal.MXID, ghost, current, joined); err != nil {
			log.Warn().Err(err).Stringer("room_id", portal.MXID).Msg("Failed to update a Space member in room")
		}
	}
}
