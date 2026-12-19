package connector

import (
	_ "embed"
	"strings"
	"text/template"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"
)

//go:embed example-config.yaml
var ExampleConfig string

type SidecarConfig struct {
	Node    string `yaml:"node"`
	Script  string `yaml:"script"`
	DataDir string `yaml:"data_dir"`
}

type OAuthConfig struct {
	PublicURL  string `yaml:"public_url"`
	Listen     string `yaml:"listen"`
	ClientName string `yaml:"client_name"`
}

type Config struct {
	AppView             string        `yaml:"appview"`
	AppViewDID          string        `yaml:"appview_did"`
	Sidecar             SidecarConfig `yaml:"sidecar"`
	OAuth               OAuthConfig   `yaml:"oauth"`
	DisplaynameTemplate string        `yaml:"displayname_template"`
	ChannelNameTemplate string        `yaml:"channel_name_template"`

	displaynameTemplate *template.Template `yaml:"-"`
	channelNameTemplate *template.Template `yaml:"-"`
}

type umConfig Config

func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode((*umConfig)(c)); err != nil {
		return err
	}
	return c.PostProcess()
}

func (c *Config) PostProcess() (err error) {
	if c.DisplaynameTemplate == "" {
		c.DisplaynameTemplate = "{{or .DisplayName .Handle}}"
	}
	if c.ChannelNameTemplate == "" {
		c.ChannelNameTemplate = "{{.Name}}"
	}
	c.displaynameTemplate, err = template.New("displayname").Parse(c.DisplaynameTemplate)
	if err != nil {
		return err
	}
	c.channelNameTemplate, err = template.New("channelname").Parse(c.ChannelNameTemplate)
	return err
}

type DisplaynameParams struct {
	DisplayName string
	Handle      string
	DID         string
}

func (c *Config) FormatDisplayname(displayName, handle, did string) string {
	var buf strings.Builder
	_ = c.displaynameTemplate.Execute(&buf, DisplaynameParams{DisplayName: displayName, Handle: handle, DID: did})
	return buf.String()
}

type ChannelNameParams struct {
	Name      string
	Category  string
	SpaceName string
}

func (c *Config) FormatChannelName(p ChannelNameParams) string {
	var buf strings.Builder
	_ = c.channelNameTemplate.Execute(&buf, p)
	return buf.String()
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "appview")
	helper.Copy(up.Str, "appview_did")
	helper.Copy(up.Str, "sidecar", "node")
	helper.Copy(up.Str, "sidecar", "script")
	helper.Copy(up.Str, "sidecar", "data_dir")
	helper.Copy(up.Str, "oauth", "public_url")
	helper.Copy(up.Str, "oauth", "listen")
	helper.Copy(up.Str, "oauth", "client_name")
	helper.Copy(up.Str, "displayname_template")
	helper.Copy(up.Str, "channel_name_template")
}

func (c *ColibriConnector) GetConfig() (example string, data any, upgrader up.Upgrader) {
	return ExampleConfig, &c.Config, &up.StructUpgrader{
		SimpleUpgrader: up.SimpleUpgrader(upgradeConfig),
		Base:           ExampleConfig,
	}
}
