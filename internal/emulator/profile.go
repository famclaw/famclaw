package emulator

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Defaults applied to profiles that omit optional fields.
const (
	DefaultRAMMB       = 2048
	DefaultCores       = 2
	DefaultBootTimeout = 120 // seconds

	// DefaultConsolePortMin/Max bound the even emulator console-port range.
	DefaultConsolePortMin = 5554
	DefaultConsolePortMax = 5584
)

// Profile is one emulator configuration: which AVD to start, with which
// hardware profile and resource limits.
//
// YAML shape (list under "emulators" in the policy/config file):
//
//	emulators:
//	  - name: dev                # unique profile alias (only name in outputs)
//	    avd: pixel_api34         # pre-created AVD started by this profile
//	    ram_mb: 2048             # emulator -memory (default 2048)
//	    cores: 2                 # emulator -cores (default 2)
//	    headless: true           # -no-window -no-audio -no-boot-anim (CI mode)
//	    console_port: 5554       # adb/emulator console port (default: first free)
//	    boot_timeout: 120        # seconds to wait for sys.boot_completed
//	    wipe_data: false         # pass -wipe-data on start
type Profile struct {
	Name        string `yaml:"name"`
	AVD         string `yaml:"avd"`
	RAMMB       int    `yaml:"ram_mb"`
	Cores       int    `yaml:"cores"`
	Headless    bool   `yaml:"headless"`
	ConsolePort int    `yaml:"console_port"`
	BootTimeout int    `yaml:"boot_timeout"`
	WipeData    bool   `yaml:"wipe_data"`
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
	for i := range profiles {
		p := &profiles[i]
		p.Name = strings.TrimSpace(p.Name)
		p.AVD = strings.TrimSpace(p.AVD)
		if p.Name == "" {
			return fmt.Errorf("emulators[%d]: name is required", i)
		}
		if strings.ContainsAny(p.Name, `/\`) || strings.Contains(p.Name, "..") {
			return fmt.Errorf("emulator name %q must not contain path separators or \"..\" (it becomes the log file name)", p.Name)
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

		if p.RAMMB <= 0 {
			p.RAMMB = DefaultRAMMB
		}
		if p.Cores <= 0 {
			p.Cores = DefaultCores
		}
		if p.BootTimeout <= 0 {
			p.BootTimeout = DefaultBootTimeout
		}
		if p.ConsolePort == 0 {
			// Auto-assign the lowest free even port in the emulator range.
			// The scan must not inherit a cursor past the range end (e.g.
			// after an explicit 5584), so always search from the bottom.
			assigned := false
			for port := DefaultConsolePortMin; port <= DefaultConsolePortMax; port += 2 {
				if !seenPort[port] {
					p.ConsolePort = port
					assigned = true
					break
				}
			}
			if !assigned {
				return fmt.Errorf("emulator %q: no free even console port in %d..%d", p.Name, DefaultConsolePortMin, DefaultConsolePortMax)
			}
		}
		if p.ConsolePort < DefaultConsolePortMin || p.ConsolePort > DefaultConsolePortMax || p.ConsolePort%2 != 0 {
			return fmt.Errorf("emulator %q: console_port %d must be an even port in %d..%d", p.Name, p.ConsolePort, DefaultConsolePortMin, DefaultConsolePortMax)
		}
		if seenPort[p.ConsolePort] {
			return fmt.Errorf("emulator %q: console_port %d already assigned", p.Name, p.ConsolePort)
		}
		seenPort[p.ConsolePort] = true
	}
	return nil
}

// Serial is the adb transport serial for this profile's emulator
// ("emulator-5554" for console port 5554).
func (p Profile) Serial() string {
	return fmt.Sprintf("emulator-%d", p.ConsolePort)
}
