package commands

import (
	"bufio"
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/chrisnkuno/friday-cli/internal/core/update"
)

// `friday update` is the updater run on request (platform/update.ts: runSelfUpdate): ask the
// registry, say what it found, and — unless this is only a check — install the newer version
// through the package manager Friday was installed with, after a yes. The registry check, the
// package manager and the install are internal/core/update's, the same ones the hourly check and
// the install at exit use; this file is the conversation around them.

var semver = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

type version struct {
	major, minor, patch int
	prerelease          []string
}

func numeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// parseSemver reads the strict subset registries use; anything else never reaches a command line.
func parseSemver(value string) (version, bool) {
	m := semver.FindStringSubmatch(value)
	if m == nil {
		return version{}, false
	}
	var v version
	var err error
	for i, target := range []*int{&v.major, &v.minor, &v.patch} {
		if *target, err = strconv.Atoi(m[i+1]); err != nil {
			return version{}, false
		}
	}
	if m[4] != "" {
		v.prerelease = strings.Split(m[4], ".")
		for _, part := range v.prerelease {
			if numeric(part) && len(part) > 1 && strings.HasPrefix(part, "0") {
				return version{}, false
			}
		}
	}
	return v, true
}

// compareVersions is -1, 0 or 1 by SemVer precedence; build metadata is ignored. Both must parse.
func compareVersions(left, right version) int {
	for _, pair := range [][2]int{{left.major, right.major}, {left.minor, right.minor}, {left.patch, right.patch}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	a, b := left.prerelease, right.prerelease
	if len(a) == 0 || len(b) == 0 {
		switch {
		case len(a) == len(b):
			return 0
		case len(a) == 0:
			return 1 // a release is later than its own prereleases
		}
		return -1
	}
	for i := 0; i < max(len(a), len(b)); i++ {
		switch {
		case i >= len(a):
			return -1
		case i >= len(b):
			return 1
		case a[i] == b[i]:
			continue
		}
		an, bn := numeric(a[i]), numeric(b[i])
		switch {
		case an && bn:
			x, _ := strconv.Atoi(a[i])
			y, _ := strconv.Atoi(b[i])
			if x < y {
				return -1
			}
			return 1
		case an != bn:
			if an {
				return -1
			}
			return 1
		case a[i] < b[i]:
			return -1
		}
		return 1
	}
	return 0
}

func supportedManager(name string) bool {
	switch update.Manager(name) {
	case update.NPM, update.PNPM, update.Yarn, update.Bun:
		return true
	}
	return false
}

func (c *command) runUpdate(ctx context.Context) int {
	current := c.env.Version
	currentVersion, ok := parseSemver(current)
	if !ok {
		c.errf("Friday cannot update itself because its current version %q is invalid.\n", current)
		return ExitFailed
	}

	// The package manager named on the command line wins, then the variable, then the clues the
	// updater reads on its own. A name that is not one of the four is refused, never guessed at.
	override := strings.TrimSpace(c.inv.packageManager)
	if !c.inv.hasPackageManager {
		override = c.vars.Get("ARCHYMEDES_UPDATE_PACKAGE_MANAGER")
	}
	get := func(key string) string {
		if key == "ARCHYMEDES_PACKAGE_MANAGER" && override != "" {
			return override
		}
		return c.vars.Get(key)
	}

	latest, err := c.env.FetchLatest(ctx, get, update.Package)
	if err != nil {
		registry := update.DefaultRegistry
		for _, key := range []string{"ARCHYMEDES_UPDATE_REGISTRY", "npm_config_registry"} {
			if v := c.vars.Get(key); v != "" {
				registry = v
				break
			}
		}
		d := classifyNetworkError(err, 0, hostOf(registry), "the self-update check")
		message := d.Message
		// A refusal that is not a network fault (an insecure registry, a bad record) says so itself.
		if d.Kind == "reset" {
			message = err.Error()
		}
		c.errf("Could not check for Friday updates: %s\n", message)
		if d.Hint != "" && d.Kind != "reset" {
			c.errf("  %s\n", d.Hint)
		}
		return ExitFailed
	}
	latestVersion, ok := parseSemver(latest)
	if !ok {
		c.errf("Could not check for Friday updates: the registry returned an invalid version %q.\n", latest)
		return ExitFailed
	}

	switch precedence := compareVersions(currentVersion, latestVersion); {
	case precedence == 0:
		c.outf("Friday %s is already up to date.\n", current)
		return ExitOK
	case precedence > 0:
		c.outf("Friday %s is newer than the registry release %s.\n", current, latest)
		return ExitOK
	}
	if c.inv.check {
		c.outf("Friday %s is available (currently %s). Run `friday update` to install it.\n", latest, current)
		return ExitOK
	}

	if override != "" && !supportedManager(strings.ToLower(override)) {
		c.errf("Unsupported package manager %q. Use npm, pnpm, yarn, or bun.\n", override)
		return ExitFailed
	}
	manager := update.DetectManager(get, c.env.Executable)
	program, args := update.InstallArgv(manager, update.Package, latest)
	wouldRun := program + " " + strings.Join(args, " ")

	if !c.inv.yes {
		if !c.env.Terminal {
			c.errf("Friday %s is available, but a non-interactive update needs --yes.\n", latest)
			c.errf("Would run: %s\n", wouldRun)
			return ExitFailed
		}
		c.outf("Update Friday %s → %s with %s? [Y/n] ", current, latest, manager)
		answer, _ := bufio.NewReader(c.env.Stdin).ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "y", "yes":
		default:
			c.outf("Update cancelled.\n")
			return ExitOK
		}
	}

	c.outf("Updating Friday %s → %s with %s%s\n", current, latest, manager, c.glyph.ellipsis)
	if !c.env.Install(ctx, get, update.Package, latest) {
		reason := "the installer did not finish cleanly"
		if ctx.Err() != nil {
			reason = "it was interrupted"
		}
		c.errf("Friday update failed: %s.\n", reason)
		c.errf("You can retry manually: %s\n", wouldRun)
		return ExitFailed
	}
	c.outf("Friday %s was installed. Restart Friday to use the new version.\n", latest)
	return ExitOK
}
