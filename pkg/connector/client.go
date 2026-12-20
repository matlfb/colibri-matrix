package connector

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
)

type ColibriClient struct {
	UserLogin *bridgev2.UserLogin
	Main      *ColibriConnector
	DID       string

	wantConnected atomic.Bool
	connected     atomic.Bool

	cacheLock sync.Mutex
	spaces    map[string]*SpaceInfo
	channels  map[string]*ChannelInfo // by channel ref
	profiles  map[string]*Profile     // by ghost ID
}

var (
	_ bridgev2.NetworkAPI = (*ColibriClient)(nil)
)

type SpaceInfo struct {
	DID         string `json:"did"`
	Handle      string `json:"handle"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Picture     string `json:"picture"`
}

type ChannelInfo struct {
	Ref          string `json:"ref"`
	Space        string `json:"space"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	Description  string `json:"description"`
	Category     string `json:"category"`
	CategoryName string `json:"categoryName"`
	Private      bool   `json:"private"`
}

type Profile struct {
	DID         string `json:"did"`
	Handle      string `json:"handle"`
	DisplayName string `json:"displayName"`
	Avatar      string `json:"avatar"`
	IsBot       bool   `json:"isBot"`
	Bridge      *struct {
		Registration string `json:"registration"`
		Platform     string `json:"platform"`
		RemoteID     string `json:"remoteId"`
	} `json:"bridge"`
}

func (cl *ColibriClient) meta() *UserLoginMetadata {
	m := cl.UserLogin.Metadata.(*UserLoginMetadata)
	if m.Spaces == nil {
		m.Spaces = map[string]*SpaceSelection{}
	}
	return m
}

func (cl *ColibriClient) call(ctx context.Context, method string, params map[string]any, out any) error {
	if params == nil {
		params = map[string]any{}
	}
	params["did"] = cl.DID
	err := cl.Main.Sidecar.Call(ctx, method, params, out)
	if IsCode(err, "not_connected") && cl.wantConnected.Load() {
		// The sidecar restarted and lost the connection: open it again and retry once.
		if cerr := cl.connect(ctx); cerr == nil {
			err = cl.Main.Sidecar.Call(ctx, method, params, out)
		}
	}
	return err
}

func (cl *ColibriClient) Connect(ctx context.Context) {
	cl.wantConnected.Store(true)
	if err := cl.connect(ctx); err != nil {
		return
	}
	go func() {
		cl.syncSelected(context.WithoutCancel(ctx))
		cl.fixStaleReactions(context.WithoutCancel(ctx))
		// After the rooms queued above exist.
		time.Sleep(30 * time.Second)
		cl.syncMembers(context.WithoutCancel(ctx))
	}()
}

func (cl *ColibriClient) connect(ctx context.Context) error {
	log := zerolog.Ctx(ctx)
	cl.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	err := cl.Main.Sidecar.Call(ctx, "connect", map[string]any{"did": cl.DID}, nil)
	if err != nil {
		log.Err(err).Msg("Failed to connect to Colibri")
		if IsCode(err, "session_invalid") {
			cl.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      "colibri-session-ended",
				Message:    "Your Colibri sign-in ended. Sign in again.",
			})
		} else {
			cl.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      "colibri-connect-failed",
				Message:    err.Error(),
			})
			// Try again later; the sidecar also reconnects once it is running again.
			go func() {
				time.Sleep(time.Minute)
				if cl.wantConnected.Load() && !cl.connected.Load() {
					_ = cl.connect(ctx)
				}
			}()
		}
		return err
	}
	cl.connected.Store(true)
	cl.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	return nil
}

func (cl *ColibriClient) Disconnect() {
	cl.wantConnected.Store(false)
	cl.connected.Store(false)
	_ = cl.Main.Sidecar.Call(context.Background(), "disconnect", map[string]any{"did": cl.DID}, nil)
}

func (cl *ColibriClient) IsLoggedIn() bool {
	return cl.connected.Load()
}

func (cl *ColibriClient) LogoutRemote(ctx context.Context) {
	cl.wantConnected.Store(false)
	cl.connected.Store(false)
	_ = cl.Main.Sidecar.Call(ctx, "logout", map[string]any{"did": cl.DID}, nil)
	cl.Main.clientsLock.Lock()
	delete(cl.Main.clients, cl.DID)
	cl.Main.clientsLock.Unlock()
}

func (cl *ColibriClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return !isBridgedGhost(userID) && parseUserID(userID) == cl.DID
}

// ---------- Spaces and channels ----------

func (cl *ColibriClient) fetchSpaces(ctx context.Context) ([]*SpaceInfo, error) {
	var spaces []*SpaceInfo
	if err := cl.call(ctx, "spaces", nil, &spaces); err != nil {
		return nil, err
	}
	cl.cacheLock.Lock()
	cl.spaces = make(map[string]*SpaceInfo, len(spaces))
	for _, s := range spaces {
		cl.spaces[s.DID] = s
	}
	cl.cacheLock.Unlock()
	return spaces, nil
}

func (cl *ColibriClient) fetchChannels(ctx context.Context, space string) ([]*ChannelInfo, error) {
	var chans []*ChannelInfo
	if err := cl.call(ctx, "channels", map[string]any{"space": space}, &chans); err != nil {
		return nil, err
	}
	cl.cacheLock.Lock()
	if cl.channels == nil {
		cl.channels = map[string]*ChannelInfo{}
	}
	for _, ch := range chans {
		ch.Space = space
		cl.channels[ch.Ref] = ch
	}
	cl.cacheLock.Unlock()
	return chans, nil
}

func (cl *ColibriClient) spaceInfo(ctx context.Context, did string) *SpaceInfo {
	cl.cacheLock.Lock()
	s := cl.spaces[did]
	cl.cacheLock.Unlock()
	if s == nil {
		if _, err := cl.fetchSpaces(ctx); err == nil {
			cl.cacheLock.Lock()
			s = cl.spaces[did]
			cl.cacheLock.Unlock()
		}
	}
	return s
}

func (cl *ColibriClient) channelInfo(ctx context.Context, space, ref string) *ChannelInfo {
	cl.cacheLock.Lock()
	ch := cl.channels[ref]
	cl.cacheLock.Unlock()
	if ch == nil && space != "" {
		if _, err := cl.fetchChannels(ctx, space); err == nil {
			cl.cacheLock.Lock()
			ch = cl.channels[ref]
			cl.cacheLock.Unlock()
		}
	}
	return ch
}

func (cl *ColibriClient) rememberChannel(ch *ChannelInfo) {
	if ch == nil || ch.Ref == "" {
		return
	}
	cl.cacheLock.Lock()
	if cl.channels == nil {
		cl.channels = map[string]*ChannelInfo{}
	}
	if old := cl.channels[ch.Ref]; old != nil && ch.CategoryName == "" {
		ch.CategoryName = old.CategoryName
	}
	cl.channels[ch.Ref] = ch
	cl.cacheLock.Unlock()
}

// isSelected says whether this user brings the channel into Matrix.
func (cl *ColibriClient) isSelected(space, channel string) bool {
	return cl.meta().Spaces[space].Has(channel)
}

// syncSelected makes sure every chosen channel has its room, in its Space.
func (cl *ColibriClient) syncSelected(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	meta := cl.meta()
	for spaceDID, sel := range meta.Spaces {
		if !sel.All && len(sel.Channels) == 0 {
			continue
		}
		chans, err := cl.fetchChannels(ctx, spaceDID)
		if err != nil {
			log.Err(err).Str("space", spaceDID).Msg("Failed to list channels")
			continue
		}
		cl.queueSpace(ctx, spaceDID)
		for _, ch := range chans {
			if sel.Has(ch.Ref) {
				cl.queueChannel(ctx, ch)
			}
		}
	}
}

func (cl *ColibriClient) queueSpace(ctx context.Context, spaceDID string) {
	cl.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    cl.portalKey(spacePortalID(spaceDID)),
			CreatePortal: true,
			LogContext:   func(c zerolog.Context) zerolog.Context { return c.Str("space", spaceDID) },
		},
		GetChatInfoFunc: cl.GetChatInfo,
	})
}

func (cl *ColibriClient) queueChannel(ctx context.Context, ch *ChannelInfo) {
	cl.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    cl.portalKey(channelPortalID(ch.Ref)),
			CreatePortal: true,
			LogContext:   func(c zerolog.Context) zerolog.Context { return c.Str("channel", ch.Ref) },
		},
		GetChatInfoFunc: cl.GetChatInfo,
		// New rooms are backfilled by the bridge; existing ones catch up through live events.
		CheckNeedsBackfillFunc: func(ctx context.Context, latest *database.Message) (bool, error) {
			return latest == nil, nil
		},
	})
}

// leaveChannel removes this user's room for a channel (the room stays for other users).
func (cl *ColibriClient) leaveChannel(ctx context.Context, ref string) {
	cl.UserLogin.QueueRemoteEvent(&simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: cl.portalKey(channelPortalID(ref)),
			Sender:    cl.makeSender(cl.DID),
			Timestamp: time.Now(),
		},
		OnlyForMe: true,
	})
}

func (cl *ColibriClient) leaveSpace(ctx context.Context, spaceDID string) {
	cl.UserLogin.QueueRemoteEvent(&simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: cl.portalKey(spacePortalID(spaceDID)),
			Sender:    cl.makeSender(cl.DID),
			Timestamp: time.Now(),
		},
		OnlyForMe: true,
	})
}

func (cl *ColibriClient) selfMembers() *bridgev2.ChatMemberList {
	return &bridgev2.ChatMemberList{
		IsFull: false,
		MemberMap: map[networkid.UserID]bridgev2.ChatMember{
			makeUserID(cl.DID): {EventSender: cl.makeSender(cl.DID), Membership: event.MembershipJoin},
		},
	}
}

func (cl *ColibriClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	if isSpacePortal(portal.ID) {
		did := spaceDIDOf(portal.ID)
		s := cl.spaceInfo(ctx, did)
		if s == nil {
			return nil, fmt.Errorf("space %s not found", did)
		}
		info := &bridgev2.ChatInfo{
			Name:    ptr.Ptr(s.Name),
			Topic:   ptr.Ptr(s.Description),
			Type:    ptr.Ptr(database.RoomTypeSpace),
			Members: cl.selfMembers(),
			ExtraUpdates: func(ctx context.Context, p *bridgev2.Portal) bool {
				m := p.Metadata.(*PortalMetadata)
				changed := m.Space != did
				m.Space = did
				return changed
			},
		}
		if s.Picture != "" {
			info.Avatar = cl.avatar(s.Picture)
		}
		return info, nil
	}
	ref := string(portal.ID)
	space := portal.Metadata.(*PortalMetadata).Space
	ch := cl.channelInfo(ctx, space, ref)
	if ch == nil {
		// Unknown space: look through the user's Spaces.
		for did, sel := range cl.meta().Spaces {
			if sel.Has(ref) {
				ch = cl.channelInfo(ctx, did, ref)
				if ch != nil {
					break
				}
			}
		}
	}
	if ch == nil {
		return nil, fmt.Errorf("channel %s not found", ref)
	}
	spaceName := ""
	var avatar *bridgev2.Avatar
	if s := cl.spaceInfo(ctx, ch.Space); s != nil {
		spaceName = s.Name
		// Channels have no icon of their own: use the Space's, like Discord servers on Beeper.
		if s.Picture != "" {
			avatar = cl.avatar(s.Picture)
		}
	}
	name := cl.Main.Config.FormatChannelName(ChannelNameParams{Name: ch.Name, Category: ch.CategoryName, SpaceName: spaceName})
	spaceDID := ch.Space
	return &bridgev2.ChatInfo{
		Name:        ptr.Ptr(name),
		Topic:       ptr.Ptr(ch.Description),
		Type:        ptr.Ptr(database.RoomTypeDefault),
		Avatar:      avatar,
		ParentID:    ptr.Ptr(spacePortalID(spaceDID)),
		Members:     cl.selfMembers(),
		CanBackfill: true,
		ExtraUpdates: func(ctx context.Context, p *bridgev2.Portal) bool {
			m := p.Metadata.(*PortalMetadata)
			changed := m.Space != spaceDID
			m.Space = spaceDID
			return changed
		},
	}, nil
}

func (cl *ColibriClient) rememberProfile(p *Profile) {
	if p == nil || p.DID == "" {
		return
	}
	cl.cacheLock.Lock()
	if cl.profiles == nil {
		cl.profiles = map[string]*Profile{}
	}
	cl.profiles[string(authorUserID(p))] = p
	cl.cacheLock.Unlock()
}

func (cl *ColibriClient) userInfo(p *Profile) *bridgev2.UserInfo {
	name := cl.Main.Config.FormatDisplayname(p.DisplayName, p.Handle, p.DID)
	ids := []string{p.DID, "colibri:" + p.Handle}
	if p.Bridge != nil && p.Bridge.RemoteID != "" {
		dn := p.DisplayName
		if dn == "" {
			dn = p.Bridge.RemoteID
		}
		name = dn + " (" + platformName(p.Bridge.Platform) + ")"
		ids = []string{strings.ToLower(p.Bridge.Platform) + ":" + p.Bridge.RemoteID}
	}
	info := &bridgev2.UserInfo{
		Identifiers: ids,
		Name:        ptr.Ptr(name),
		IsBot:       ptr.Ptr(p.IsBot),
	}
	if p.Avatar != "" {
		info.Avatar = cl.avatar(p.Avatar)
	} else {
		info.Avatar = &bridgev2.Avatar{Remove: true}
	}
	return info
}

func platformName(p string) string {
	switch strings.ToLower(p) {
	case "discord":
		return "Discord"
	case "":
		return "bridged"
	}
	return strings.ToUpper(p[:1]) + p[1:]
}

func (cl *ColibriClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	did := parseUserID(ghost.ID)
	cl.cacheLock.Lock()
	p := cl.profiles[string(ghost.ID)]
	cl.cacheLock.Unlock()
	if p == nil && isBridgedGhost(ghost.ID) {
		// Only their messages say who they are; the ghost keeps the last name it got.
		return nil, nil
	}
	if p == nil {
		p = &Profile{}
		if err := cl.call(ctx, "profile", map[string]any{"actor": did}, p); err != nil {
			return nil, err
		}
		cl.rememberProfile(p)
	}
	return cl.userInfo(p), nil
}

type download struct {
	Path     string `json:"path"`
	MimeType string `json:"mimeType"`
	Size     int64  `json:"size"`
}

// fetch downloads a file from Colibri's blob proxy through the sidecar.
func (cl *ColibriClient) fetch(ctx context.Context, url string) ([]byte, string, error) {
	var d download
	if err := cl.call(ctx, "download", map[string]any{"url": url}, &d); err != nil {
		return nil, "", err
	}
	defer os.Remove(d.Path)
	data, err := os.ReadFile(d.Path)
	return data, d.MimeType, err
}

func (cl *ColibriClient) avatar(url string) *bridgev2.Avatar {
	return &bridgev2.Avatar{
		ID: networkid.AvatarID(url),
		Get: func(ctx context.Context) ([]byte, error) {
			data, _, err := cl.fetch(ctx, url)
			return data, err
		},
	}
}
