package emulator

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Defaults applied to profiles that omit optional fields.
const (
	DefaultAPI         = 34
	DefaultArch        = "x86_64"
	DefaultImageSource = "google_apis"
	DefaultRAMMB       = 2048
	DefaultCores       = 2
	DefaultBootTimeout = 120 // seconds
)

// Profile is one emulator configuration: which AVD to run, with which
// hardware profile and resource limits, and how to keep it alive.
//
// YAML shape (list under "emulators" in the policy/config file):
//
//	emulators:
//	  - name: dev                # unique profile alias (only name in outputs)
//	    avd: pixel_api34         # AVD name created/started by this profile
//	    api: 34                  # system-image API level (default 34)
//	    arch: x86_64             # system-image ABI (default x86_64)
//	    image_source: google_apis  # google_apis | google_apis_with_playstore | default
//	    device_profile: pixel_7  # avdmanager --device hardware profile
//	    ram_mb: 2048             # emulator -memory (default 2048)
//	    cores: 2                 # emulator -cores (default 2)
//	    headless: true           # -no-window -no-audio -no-boot-anim (CI mode)
//	    console_port: 5554       # adb/emulator console port (default: first free)
//	    boot_timeout: 120        # seconds to wait for sys.boot_completed
//	    snapshot: clean_boot     # snapshot to load after boot (optional)
//	    wipe_data: false         # pass -wipe-data on start
//	    max_restarts: 2          # auto-restart budget per profile (default 0 = off)
type Profile struct {
	Name          string `yaml:"name"`
	AVD           string `yaml:"avd"`
	API           int    `yaml:"api"`
	Arch          string `yaml:"arch"`
	ImageSource   string `yaml:"image_source"`
	DeviceProfile string `yaml:"device_profile"`
	RAMMB         int    `yaml:"ram_mb"`
	Cores         int    `yaml:"cores"`
	Headless      bool   `yaml:"headless"`
	ConsolePort   int    `yaml:"console_port"`
	BootTimeout   int    `yaml:"boot_timeout"`
	Snapshot      string `yaml:"snapshot"`
	WipeData      bool   `yaml:"wipe_data"`
	MaxRestarts   int    `yaml:"max_restarts"`
}

// profileFile is the on-disk shape of an emulator config file.
type profileFile struct {
	Emulators []Profile `yaml:"emulators"`
}

// LoadProfiles reads the YAML file at path, applies defaults, and validates.
// An empty path yields no profiles (emulator management disabled) so the
// server can start without an emulator config, mirroring the policy-file
// stub-mode convention.
func LoadProfiles(path string) ([]Profile, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading emulator config %q: %w", path, err)
	}
	var pf profileFile
	if err := yaml.Unmarshal(raw, &pf); err != nil {
		return nil, fmt.Errorf("parsing emulator config %q: %w", path, err)
	}
	if err := NormalizeProfiles(pf.Emulators); err != nil {
		return nil, fmt.Errorf("validating emulator config %q: %w", path, err)
	}
	return pf.Emulators, nil
}

// NormalizeProfiles applies defaults in place and enforces the config
// invariants: unique names, unique AVDs, unique even console ports in the
// emulator range, positive RAM/cores, and a positive boot timeout.
func NormalizeProfiles(profiles []Profile) error {
	seenName := make(map[string]bool, len(profiles))
	seenAVD := make(map[string]bool, len(profiles))
	seenPort := make(map[int]bool, len(profiles))
	nextPort := 5554
	for i := range profiles {
		p := &profiles[i]
		p.Name = strings.TrimSpace(p.Name)
		p.AVD = strings.TrimSpace(p.AVD)
		if p.Name == "" {
			return fmt.Errorf("emulators[%d]: name is required", i)
		}
		if seenName[p.Name] {
			return fmt.Errorf("duplicate emulator name %q", p.Name)
		}
		seenName[p.Name] = true
		if p.AVD == "" {
			return fmt.Errorf("emulator %q: avd is required", p.Name)
		}
		if seenAVD[p.AVD] {
			return fmt.Errorf("duplicate avd %q (profiles must not share one AVD)", p.AVD)
		}
		seenAVD[p.AVD] = true

		if p.API <= 0 {
			p.API = DefaultAPI
		}
		if strings.TrimSpace(p.Arch) == "" {
			p.Arch = DefaultArch
		}
		if strings.TrimSpace(p.ImageSource) == "" {
			p.ImageSource = DefaultImageSource
		}
		if p.RAMMB <= 0 {
			p.RAMMB = DefaultRAMMB
		}
		if p.Cores <= 0 {
			p.Cores = DefaultCores
		}
		if p.BootTimeout <= 0 {
			p.BootTimeout = DefaultBootTimeout
		}
		if p.MaxRestarts < 0 {
			p.MaxRestarts = 0
		}
		if p.ConsolePort == 0 {
			// Auto-assign the next free even port from the emulator range.
			for seenPort[nextPort] {
				nextPort += 2
			}
			p.ConsolePort = nextPort
		}
		if p.ConsolePort < 5554 || p.ConsolePort > 5584 || p.ConsolePort%2 != 0 {
			return fmt.Errorf("emulator %q: console_port %d must be an even port in 5554..5584", p.Name, p.ConsolePort)
		}
		if seenPort[p.ConsolePort] {
			return fmt.Errorf("emulator %q: console_port %d already assigned", p.Name, p.ConsolePort)
		}
		seenPort[p.ConsolePort] = true
		nextPort = p.ConsolePort + 2
	}
	return nil
}

// SystemImagePackage is the sdkmanager package path for this profile's
// system image, e.g. "system-images;android-34;google_apis;x86_64".
func (p Profile) SystemImagePackage() string {
	return fmt.Sprintf("system-images;android-%d;%s;%s", p.API, p.ImageSource, p.Arch)
}

// Serial is the adb transport serial for this profile's emulator
// ("emulator-5554" for console port 5554).
func (p Profile) Serial() string {
	return fmt.Sprintf("emulator-%d", p.ConsolePort)
}
