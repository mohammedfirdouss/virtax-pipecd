package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pipe-cd/piped-plugin-sdk-go/unit"
)

// AppSpec is the application config under `spec.plugins.virtax` in app.pipecd.yaml.
type AppSpec struct {
	// Name of the app. Machines, ports and points are labelled with it.
	Name string `json:"name"`
	// Image is the OCI reference the new version's boot disk is made from.
	Image string `json:"image"`
	// Port the app listens on inside the machine.
	Port uint32 `json:"port"`
	// CPUs of the new machine. Default 1.
	CPUs uint32 `json:"cpus,omitempty"`
	// MemoryMiB of the new machine. Default 512.
	MemoryMiB uint64 `json:"memoryMiB,omitempty"`
	// Args the machine runs, as `vx machine create ... -- ARGS`.
	Args []string `json:"args,omitempty"`
	// Data is the disk the app keeps its state on, apart from the boot disk.
	// Each release machine gets a copy of the live machine's data disk, so a
	// new version boots from its own image with live state.
	Data *DataSpec `json:"data,omitempty"`
	// Rehearse configures VIRTAX_REHEARSE.
	Rehearse *RehearseSpec `json:"rehearse,omitempty"`
	// Canary configures VIRTAX_CANARY.
	Canary *CanarySpec `json:"canary,omitempty"`
	// KeepPoints is how many rollback points VIRTAX_PROMOTE and VIRTAX_RESTORE
	// keep, newest first, this deployment's included. Default 3.
	KeepPoints uint32 `json:"keepPoints,omitempty"`
}

// DataSpec is where the app's data disk is mounted in every machine.
type DataSpec struct {
	// MountAt is the absolute path the app keeps its data under, such as /var/lib/paylane.
	MountAt string `json:"mountAt"`
	// SizeMiB of the empty data disk the first deployment makes. Default 1024.
	SizeMiB uint64 `json:"sizeMiB,omitempty"`
}

// RehearseSpec is the command run in a machine booted from the new version's
// image, with a copy of the live machine's data disk, on a sealed network.
type RehearseSpec struct {
	Command []string      `json:"command"`
	Timeout unit.Duration `json:"timeout,omitempty"`
	// Smoke, when set, starts the new version serving on the migrated copy,
	// still on the sealed network, and sends it these requests.
	Smoke []SmokeCheck `json:"smoke,omitempty"`
}

// SmokeCheck is one HTTP request sent to the rehearsed app on its port over
// Inside/Tunnel, and what the answer must be.
type SmokeCheck struct {
	// Method of the request. Default GET.
	Method string `json:"method,omitempty"`
	// Path of the request, starting with /, with any query.
	Path string `json:"path"`
	// Status the answer must have. Default 200.
	Status int `json:"status,omitempty"`
	// Contains, when set, must appear in the answer's body.
	Contains string `json:"contains,omitempty"`
}

// CanarySpec is what VIRTAX_CANARY checks on the new machine.
type CanarySpec struct {
	// HTTPPath is fetched on the app port over Inside/Tunnel; 2xx/3xx passes.
	HTTPPath string `json:"httpPath,omitempty"`
	// Command is run inside the new machine; exit code 0 passes.
	Command []string `json:"command,omitempty"`
	// Duration the checks keep passing for. Default 1m.
	Duration unit.Duration `json:"duration,omitempty"`
	// Interval between checks. Default 5s.
	Interval unit.Duration `json:"interval,omitempty"`
	// MaxMemoryMiB fails the canary when the guest uses more (from /proc/meminfo). 0 means no limit.
	MaxMemoryMiB uint64 `json:"maxMemoryMiB,omitempty"`
}

// Validate is called by the SDK when it parses the app config.
func (s *AppSpec) Validate() error {
	var errs []error
	if s.Name == "" {
		errs = append(errs, errors.New("name is required"))
	}
	if s.Image == "" {
		errs = append(errs, errors.New("image is required"))
	}
	if s.Port == 0 || s.Port > 65535 {
		errs = append(errs, fmt.Errorf("port must be 1-65535, got %d", s.Port))
	}
	if d := s.Data; d != nil && (!strings.HasPrefix(d.MountAt, "/") || d.MountAt == "/") {
		errs = append(errs, fmt.Errorf("data.mountAt must be an absolute path other than /, got %q", d.MountAt))
	}
	if r := s.Rehearse; r != nil {
		if len(r.Command) == 0 || r.Command[0] == "" {
			errs = append(errs, errors.New("rehearse.command is required"))
		}
		if r.Timeout.Duration() < 0 {
			errs = append(errs, errors.New("rehearse.timeout must not be negative"))
		}
		if s.Data == nil {
			errs = append(errs, errors.New("rehearse needs data.mountAt: it runs against a copy of the live data disk"))
		}
		for i, c := range r.Smoke {
			if !strings.HasPrefix(c.Path, "/") {
				errs = append(errs, fmt.Errorf("rehearse.smoke[%d].path must start with /, got %q", i, c.Path))
			}
			if c.Method != "" && !smokeMethods[c.Method] {
				errs = append(errs, fmt.Errorf("rehearse.smoke[%d].method must be one of GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS, got %q", i, c.Method))
			}
			if c.Status != 0 && (c.Status < 100 || c.Status > 599) {
				errs = append(errs, fmt.Errorf("rehearse.smoke[%d].status must be 100-599, got %d", i, c.Status))
			}
		}
	}
	if c := s.Canary; c != nil {
		if c.HTTPPath == "" && len(c.Command) == 0 && c.MaxMemoryMiB == 0 {
			errs = append(errs, errors.New("canary needs httpPath, command or maxMemoryMiB"))
		}
		if c.Duration.Duration() < 0 || c.Interval.Duration() < 0 {
			errs = append(errs, errors.New("canary.duration and canary.interval must not be negative"))
		}
		if c.HTTPPath != "" && !strings.HasPrefix(c.HTTPPath, "/") {
			errs = append(errs, fmt.Errorf("canary.httpPath must start with /, got %q", c.HTTPPath))
		}
	}
	return errors.Join(errs...)
}

func (s *AppSpec) cpus() uint32 {
	if s.CPUs == 0 {
		return 1
	}
	return s.CPUs
}

func (s *AppSpec) memoryBytes() uint64 {
	if s.MemoryMiB == 0 {
		return 512 << 20
	}
	return s.MemoryMiB << 20
}

func (s *AppSpec) keepPoints() int {
	if s.KeepPoints == 0 {
		return 3
	}
	return int(s.KeepPoints)
}

func (d *DataSpec) sizeBytes() uint64 {
	if d.SizeMiB == 0 {
		return 1024 << 20
	}
	return d.SizeMiB << 20
}

func (r *RehearseSpec) timeout() time.Duration {
	if r.Timeout == 0 {
		return 5 * time.Minute
	}
	return r.Timeout.Duration()
}

var smokeMethods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true}

func (c SmokeCheck) method() string {
	if c.Method == "" {
		return "GET"
	}
	return c.Method
}

func (c SmokeCheck) status() int {
	if c.Status == 0 {
		return 200
	}
	return c.Status
}

func (c *CanarySpec) duration() time.Duration {
	if c.Duration == 0 {
		return time.Minute
	}
	return c.Duration.Duration()
}

func (c *CanarySpec) interval() time.Duration {
	if c.Interval == 0 {
		return 5 * time.Second
	}
	return c.Interval.Duration()
}

// DeployTargetConfig is the deploy target config in the piped config.
type DeployTargetConfig struct {
	// Address of the control API: `10.0.0.10:7400` (with plaintext) or `api.example.com:443`.
	Address string `json:"address"`
	// APIKeyEnv names the environment variable holding the API key. Default VIRTAX_API_KEY.
	APIKeyEnv string `json:"apiKeyEnv,omitempty"`
	// Plaintext dials without TLS, for a control node inside the cluster network.
	Plaintext bool `json:"plaintext,omitempty"`
	// CAFile is a PEM file trusted for TLS, such as .virtax-state/ca.pem.
	CAFile string `json:"caFile,omitempty"`
	// Network the app's machines join: a name (made if missing) or an id (net_...).
	Network string `json:"network"`
	// PortRange the public ports are allocated from. Default: the first range for ports.
	PortRange string `json:"portRange,omitempty"`
	// RegistryCredential is the id (rgc_...) of saved registry credentials
	// that images are fetched with, from `vx registry-credential create`.
	RegistryCredential string `json:"registryCredential,omitempty"`
}

func (c *DeployTargetConfig) apiKeyEnv() string {
	if c.APIKeyEnv == "" {
		return "VIRTAX_API_KEY"
	}
	return c.APIKeyEnv
}
