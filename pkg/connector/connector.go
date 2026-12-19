package connector

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"
)

type ColibriConnector struct {
	Bridge  *bridgev2.Bridge
	Config  Config
	Sidecar *Sidecar

	icon id.ContentURIString

	clientsLock sync.RWMutex
	clients     map[string]*ColibriClient // by account DID
}

var _ bridgev2.NetworkConnector = (*ColibriConnector)(nil)

func (c *ColibriConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "Colibri",
		NetworkURL:           "https://colibri.social",
		NetworkIcon:          c.icon,
		NetworkID:            "colibri",
		BeeperBridgeType:     "colibri",
		DefaultPort:          29351,
		DefaultCommandPrefix: "!colibri",
	}
}

func (c *ColibriConnector) Init(bridge *bridgev2.Bridge) {
	c.Bridge = bridge
	c.clients = make(map[string]*ColibriClient)
	if proc, ok := bridge.Commands.(*commands.Processor); ok {
		proc.AddHandlers(cmdSpaces, cmdChannels, cmdBridge, cmdUnbridge)
	}
}

func (c *ColibriConnector) Start(ctx context.Context) error {
	dataDir, err := filepath.Abs(c.Config.Sidecar.DataDir)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	c.Sidecar = &Sidecar{
		Node:   c.Config.Sidecar.Node,
		Script: c.Config.Sidecar.Script,
		Env: []string{
			"COLIBRI_DATA_DIR=" + dataDir,
			"COLIBRI_APPVIEW=" + c.Config.AppView,
			"COLIBRI_APPVIEW_DID=" + c.Config.AppViewDID,
			"COLIBRI_OAUTH_PUBLIC_URL=" + c.Config.OAuth.PublicURL,
			"COLIBRI_OAUTH_LISTEN=" + c.Config.OAuth.Listen,
			"COLIBRI_OAUTH_CLIENT_NAME=" + c.Config.OAuth.ClientName,
		},
		Log:     c.Bridge.Log.With().Str("component", "colibri sidecar").Logger(),
		OnEvent: c.handleSidecarEvent,
		OnReady: c.reconnectAll,
	}
	c.Sidecar.Start()
	c.ensureIcon(ctx)
	return nil
}

func (c *ColibriConnector) Stop() {
	if c.Sidecar != nil {
		c.Sidecar.Stop()
	}
}

func (c *ColibriConnector) getClient(did string) *ColibriClient {
	c.clientsLock.RLock()
	defer c.clientsLock.RUnlock()
	return c.clients[did]
}

// After a sidecar restart, the Colibri connections it held are gone: open them again.
func (c *ColibriConnector) reconnectAll() {
	c.clientsLock.RLock()
	list := make([]*ColibriClient, 0, len(c.clients))
	for _, cl := range c.clients {
		if cl.wantConnected.Load() {
			list = append(list, cl)
		}
	}
	c.clientsLock.RUnlock()
	for _, cl := range list {
		go cl.connect(cl.UserLogin.Log.WithContext(context.Background()))
	}
}

func (c *ColibriConnector) handleSidecarEvent(name, login string, data json.RawMessage) {
	cl := c.getClient(login)
	if cl == nil {
		return
	}
	cl.handleEvent(name, data)
}

func (c *ColibriConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	cl := &ColibriClient{UserLogin: login, Main: c, DID: string(login.ID)}
	login.Client = cl
	c.clientsLock.Lock()
	c.clients[cl.DID] = cl
	c.clientsLock.Unlock()
	return nil
}

func makeUserLoginID(did string) networkid.UserLoginID {
	return networkid.UserLoginID(did)
}
