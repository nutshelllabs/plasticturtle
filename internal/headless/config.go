package headless

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode"
	"unicode/utf8"

	"github.com/kenkeiter/plasticturtle/internal/config"
)

// Floors for the resource overrides. They match a .plasticturtle file's.
const (
	minCPU       = 1
	minMemoryMiB = 512
)

// MaxKeyBytes bounds a --key.
const MaxKeyBytes = 256

// Config is the headless config `vm create` and `vm start` read on stdin. It
// is its own documented schema, not the .plasticturtle file's: there is no
// project, no trust hash and no implicit project share.
type Config struct {
	Image   string   `json:"image,omitempty"`
	CPU     *int     `json:"cpu,omitempty"`
	Memory  *int     `json:"memory,omitempty"` // MiB; absent = inherit
	Network *Network `json:"network"`
	Mounts  []Mount  `json:"mounts"`

	// ReversePorts are guest-to-host forwards over the supervisor's ssh
	// connection. Never nil once normalized.
	ReversePorts []ReversePort `json:"reverse_ports"`
}

// ReversePort forwards guest 127.0.0.1:VMPort to host 127.0.0.1:HostPort.
type ReversePort struct {
	VMPort   int `json:"vm_port"`
	HostPort int `json:"host_port"`
}

// MinReverseVMPort is the lowest guest port a reverse forward may use. sshd
// binds a remote forward as the login user, and an unprivileged user cannot
// listen below 1024.
const MinReverseVMPort = 1024

// ValidateReversePorts checks the reverse_ports rules: vm_port in
// 1024–65535 and unique, host_port in 1–65535.
func ValidateReversePorts(rps []ReversePort) error {
	var errs []error
	seen := map[int]int{}
	for i, rp := range rps {
		switch {
		case rp.VMPort >= 1 && rp.VMPort < MinReverseVMPort:
			errs = append(errs, fmt.Errorf("reverse_ports[%d].vm_port: %d is privileged; the guest's sshd binds a remote forward as the login user, which cannot listen below %d", i, rp.VMPort, MinReverseVMPort))
		case rp.VMPort < 1 || rp.VMPort > 65535:
			errs = append(errs, fmt.Errorf("reverse_ports[%d].vm_port: must be %d–65535, got %d", i, MinReverseVMPort, rp.VMPort))
		default:
			if first, dup := seen[rp.VMPort]; dup {
				errs = append(errs, fmt.Errorf("reverse_ports[%d].vm_port: %d is already used by reverse_ports[%d]", i, rp.VMPort, first))
			} else {
				seen[rp.VMPort] = i
			}
		}
		if rp.HostPort < 1 || rp.HostPort > 65535 {
			errs = append(errs, fmt.Errorf("reverse_ports[%d].host_port: must be 1–65535, got %d", i, rp.HostPort))
		}
	}
	return errors.Join(errs...)
}

// Network is the required firewall block.
type Network struct {
	Policy string   `json:"policy"`
	Allow  []string `json:"allow,omitempty"`
}

// Mount is one directory share.
type Mount struct {
	Name     string `json:"name"`
	HostPath string `json:"host_path"`
	ReadOnly bool   `json:"read_only"`
}

// ParseConfig reads exactly one strict JSON object from r, validates it and
// returns it normalized (allowlist lowercased and de-duplicated, mounts never
// nil). requireImage is false only for `vm start`, whose config may omit the
// image it already has. Every failure is an invalid_config *Error.
func ParseConfig(r io.Reader, requireImage bool) (*Config, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, Errorf(CodeInvalidConfig, "read config: %v", err)
	}
	c, err := decodeConfig(raw)
	if err != nil {
		return nil, Errorf(CodeInvalidConfig, "config: %v", err)
	}
	if err := c.validate(requireImage); err != nil {
		return nil, Errorf(CodeInvalidConfig, "config is not valid: %v", err)
	}
	c.normalize()
	return c, nil
}

// DecodeStored reads back a config this package normalized and stored. It is
// not re-validated: a mount directory removed since is the supervisor's
// boot-time complaint, not a reason to make the record unreadable.
func DecodeStored(raw []byte) (*Config, error) {
	c, err := decodeConfig(raw)
	if err != nil {
		return nil, fmt.Errorf("stored config: %w", err)
	}
	return c, nil
}

func decodeConfig(raw []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c *Config
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("no config on stdin")
		}
		return nil, err
	}
	if c == nil {
		return nil, errors.New("config must be a JSON object, not null")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the config object")
	}
	return c, nil
}

func (c *Config) validate(requireImage bool) error {
	var errs []error
	if requireImage && c.Image == "" {
		errs = append(errs, errors.New("image: required"))
	}
	if c.CPU != nil && *c.CPU < minCPU {
		errs = append(errs, fmt.Errorf("cpu: must be at least %d, got %d", minCPU, *c.CPU))
	}
	if c.Memory != nil && *c.Memory < minMemoryMiB {
		errs = append(errs, fmt.Errorf("memory: must be at least %d MiB, got %d", minMemoryMiB, *c.Memory))
	}
	if c.Network == nil {
		// Fail closed: there is no default policy to fall back on.
		errs = append(errs, errors.New("network: required ({\"policy\":\"open\"} or {\"policy\":\"restricted\",\"allow\":[...]})"))
	} else if err := config.ValidateNetwork(c.Network.config()); err != nil {
		errs = append(errs, err)
	}
	seen := map[string]int{}
	for i, m := range c.Mounts {
		if !config.ValidMountName(m.Name) {
			errs = append(errs, fmt.Errorf("mounts[%d].name: %q must match [a-zA-Z0-9_-]+", i, m.Name))
		} else if first, dup := seen[m.Name]; dup {
			errs = append(errs, fmt.Errorf("mounts[%d].name: %q is already used by mounts[%d]", i, m.Name, first))
		} else {
			seen[m.Name] = i
		}
		if !filepath.IsAbs(m.HostPath) {
			errs = append(errs, fmt.Errorf("mounts[%d].host_path: %q is not absolute", i, m.HostPath))
			continue
		}
		if st, err := os.Stat(m.HostPath); err != nil {
			errs = append(errs, fmt.Errorf("mounts[%d].host_path: %v", i, err))
		} else if !st.IsDir() {
			errs = append(errs, fmt.Errorf("mounts[%d].host_path: %s is not a directory", i, m.HostPath))
		}
	}
	if err := ValidateReversePorts(c.ReversePorts); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c *Config) normalize() {
	rn := config.ResolveNetwork(c.Network.config())
	c.Network = &Network{Policy: string(rn.Policy), Allow: rn.Allow}
	if c.Mounts == nil {
		c.Mounts = []Mount{}
	}
	if c.ReversePorts == nil {
		c.ReversePorts = []ReversePort{}
	}
}

func (n *Network) config() *config.Network {
	return &config.Network{Policy: config.NetPolicy(n.Policy), Allow: n.Allow}
}

// Restricted reports whether the config asks for the domain firewall.
func (c *Config) Restricted() bool {
	return c.Network != nil && c.Network.Policy == string(config.NetRestricted)
}

// Resolved renders the config as the supervisor's config snapshot. There is
// no project path: a held instance has no project.
func (c *Config) Resolved() *config.Resolved {
	r := &config.Resolved{Image: c.Image}
	if c.CPU != nil {
		r.CPU = *c.CPU
	}
	if c.Memory != nil {
		r.Memory = *c.Memory
	}
	if c.Network != nil {
		r.Network = config.ResolveNetwork(c.Network.config())
	}
	for _, m := range c.Mounts {
		mode := config.ModeRW
		if m.ReadOnly {
			mode = config.ModeRO
		}
		r.Mounts = append(r.Mounts, config.ResolvedMount{Name: m.Name, HostPath: m.HostPath, Mode: mode})
	}
	return r
}

// ValidateKey enforces the --key rules: 1–256 bytes of valid UTF-8 with no
// control characters. A violation is an invalid_argument *Error.
func ValidateKey(key string) error {
	switch {
	case key == "":
		return Errorf(CodeInvalidArgument, "--key: must not be empty")
	case len(key) > MaxKeyBytes:
		return Errorf(CodeInvalidArgument, "--key: %d bytes is longer than %d", len(key), MaxKeyBytes)
	case !utf8.ValidString(key):
		return Errorf(CodeInvalidArgument, "--key: not valid UTF-8")
	}
	for _, r := range key {
		if unicode.IsControl(r) {
			return Errorf(CodeInvalidArgument, "--key: contains control character %U", r)
		}
	}
	return nil
}
