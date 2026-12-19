package connector

import (
	"context"
	"fmt"
	"strings"

	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"
)

const loginFlowOAuth = "oauth"

func (c *ColibriConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{{
		Name:        l10n.Unlocalized("Sign in with your atproto account"),
		Description: l10n.Unlocalized("Sign in on your account's own server (Bluesky or any PDS). The bridge only gets the Colibri messages permission."),
		ID:          loginFlowOAuth,
	}}
}

func (c *ColibriConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != loginFlowOAuth {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &OAuthLogin{User: user, Main: c}, nil
}

type OAuthLogin struct {
	User  *bridgev2.User
	Main  *ColibriConnector
	State string
	URL   string
}

var (
	_ bridgev2.LoginProcessUserInput      = (*OAuthLogin)(nil)
	_ bridgev2.LoginProcessDisplayAndWait = (*OAuthLogin)(nil)
)

const (
	stepHandle = "social.colibri.matrix.handle"
	stepPaste  = "social.colibri.matrix.paste"
	stepWait   = "social.colibri.matrix.wait"
	stepDone   = "social.colibri.matrix.complete"
)

func (o *OAuthLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       stepHandle,
		Instructions: l10n.Unlocalized("Enter the handle of the account you use on Colibri."),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{{
				Type:        bridgev2.LoginInputFieldTypeUsername,
				ID:          "handle",
				Name:        l10n.Unlocalized("Handle"),
				Description: l10n.Unlocalized("Your handle, e.g. alice.bsky.social"),
			}},
		},
	}, nil
}

func (o *OAuthLogin) Cancel() {
	if o.State != "" {
		_ = o.Main.Sidecar.Call(context.Background(), "oauth.cancel", map[string]string{"state": o.State}, nil)
	}
}

type oauthStart struct {
	URL   string `json:"url"`
	State string `json:"state"`
	Mode  string `json:"mode"`
}

type oauthResult struct {
	DID    string `json:"did"`
	Handle string `json:"handle"`
}

func (o *OAuthLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if pasted, ok := input["url"]; ok && o.State != "" {
		var res oauthResult
		if err := o.Main.Sidecar.Call(ctx, "oauth.finish", map[string]string{"url": pasted}, &res); err != nil {
			return nil, err
		}
		return o.finish(ctx, res)
	}
	handle := strings.TrimPrefix(strings.TrimSpace(input["handle"]), "@")
	if handle == "" {
		return nil, fmt.Errorf("enter a handle")
	}
	var start oauthStart
	if err := o.Main.Sidecar.Call(ctx, "oauth.start", map[string]string{"handle": handle}, &start); err != nil {
		return nil, fmt.Errorf("couldn't start the sign-in: %w", err)
	}
	o.State, o.URL = start.State, start.URL
	if start.Mode == "callback" {
		return &bridgev2.LoginStep{
			Type:   bridgev2.LoginStepTypeDisplayAndWait,
			StepID: stepWait,
			Instructions: l10n.Unlocalized(fmt.Sprintf("Open this link and allow access. The bridge only asks for your Colibri messages.\n\n%s\n\n"+
				"This page then says you're connected, and you can come back here.", start.URL)),
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{Type: bridgev2.LoginDisplayTypeNothing},
		}, nil
	}
	return &bridgev2.LoginStep{
		Type:   bridgev2.LoginStepTypeUserInput,
		StepID: stepPaste,
		Instructions: l10n.Unlocalized(fmt.Sprintf("1. Open this link and allow access:\n\n%s\n\n"+
			"2. Your browser then fails to load a page starting with http://127.0.0.1/callback. That's expected: "+
			"copy that whole address from the address bar and send it here.", start.URL)),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{{
				Type:        bridgev2.LoginInputFieldTypeURL,
				ID:          "url",
				Name:        l10n.Unlocalized("Address"),
				Description: l10n.Unlocalized("The address your browser ended on (http://127.0.0.1/callback?…)"),
			}},
		},
	}, nil
}

func (o *OAuthLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	var res oauthResult
	if err := o.Main.Sidecar.Call(ctx, "oauth.wait", map[string]any{"state": o.State}, &res); err != nil {
		return nil, err
	}
	return o.finish(ctx, res)
}

func (o *OAuthLogin) finish(ctx context.Context, res oauthResult) (*bridgev2.LoginStep, error) {
	o.State = ""
	ul, err := o.User.NewLogin(ctx, &database.UserLogin{
		ID:         makeUserLoginID(res.DID),
		RemoteName: res.Handle,
		RemoteProfile: status.RemoteProfile{
			Username: res.Handle,
		},
		Metadata: &UserLoginMetadata{Handle: res.Handle, Spaces: map[string]*SpaceSelection{}},
	}, &bridgev2.NewLoginParams{
		DeleteOnConflict: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to save the login: %w", err)
	}
	cl := ul.Client.(*ColibriClient)
	go cl.Connect(ul.Log.WithContext(context.Background()))
	return &bridgev2.LoginStep{
		Type:   bridgev2.LoginStepTypeComplete,
		StepID: stepDone,
		Instructions: l10n.Unlocalized(fmt.Sprintf("Signed in as %s. Nothing is bridged yet: send `spaces` to list your Spaces, "+
			"then `channels <space>` and `bridge <space> <channels>` to choose what comes here.", res.Handle)),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}
