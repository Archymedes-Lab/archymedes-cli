package sandbox

import (
	"regexp"
	"slices"
	"strings"
)

// Preset is a prebuilt sandbox image for one kind of work. Programs is what the built image
// ships, not what one might wish it shipped. It is the port of
// packages/core/src/sandbox-templates.ts.
type Preset struct {
	ID          string
	Label       string
	Description string
	// TemplateAlias is the E2B template a sandbox of this preset is created from.
	TemplateAlias string
	// Programs is what the image ships; PresetPrograms narrows it to what the policy permits.
	Programs []string
}

// DefaultPresetID is the preset a session gets when it asks for none.
const DefaultPresetID = "general"

// DefaultDockerImage is the image for a Docker sandbox when neither --docker-image nor
// DOCKER_CODING_IMAGE names one: plain Debian, which every Docker install can pull.
const DefaultDockerImage = "debian:stable-slim"

var presets = []Preset{
	{
		ID:            "general",
		Label:         "General",
		Description:   "The stock image: Python, Node and git, with no extra tooling. Fastest to start.",
		TemplateAlias: "base",
		Programs:      []string{"npm", "git", "node", "python", "python3", "ls", "pwd", "find"},
	},
	{
		ID:            "python-data",
		Label:         "Python + data",
		Description:   "Python with pytest, uv and ripgrep for scripting, analysis and test-driven work.",
		TemplateAlias: "circuit-python-data",
		Programs:      []string{"git", "python", "python3", "pytest", "uv", "rg", "ls", "pwd", "find"},
	},
	{
		ID:            "node-web",
		Label:         "Node + web",
		Description:   "Node with npm, bun and ripgrep for JavaScript and TypeScript projects.",
		TemplateAlias: "circuit-node-web",
		Programs:      []string{"npm", "bun", "node", "git", "rg", "ls", "pwd", "find"},
	},
	{
		ID:            "next-app",
		Label:         "Deployable Next.js app",
		Description:   "A production Next.js starter with dependencies installed for verified mobile web-app builds.",
		TemplateAlias: "circuit-next-web",
		Programs:      []string{"npm", "bun", "node", "git", "rg", "ls", "pwd", "find"},
	},
}

func clonePreset(p Preset) Preset {
	p.Programs = slices.Clone(p.Programs)
	return p
}

// Presets is every preset, the default first.
func Presets() []Preset {
	out := make([]Preset, len(presets))
	for i, p := range presets {
		out[i] = clonePreset(p)
	}
	return out
}

// FindPreset is the preset with this id, or the default for an id nobody knows: a session that
// cannot start because of a stale setting is a worse answer than the stock image.
func FindPreset(id string) Preset {
	for _, p := range presets {
		if p.ID == id {
			return clonePreset(p)
		}
	}
	return clonePreset(presets[0])
}

// PresetPrograms is what a preset may offer a model: what its image ships, narrowed to what the
// policy permits. Declaring a program in a preset never makes it runnable.
func PresetPrograms(preset Preset) []string {
	var out []string
	for _, program := range preset.Programs {
		if slices.Contains(allowedPrograms, program) {
			out = append(out, program)
		}
	}
	return out
}

var (
	asksToCreate    = regexp.MustCompile(`\b(build|create|make|develop|design|scaffold|launch)\b`)
	namesAnApp      = regexp.MustCompile(`\b(app|application|website|dashboard|portal|platform|web ?app|saas)\b`)
	namesWebSurface = regexp.MustCompile(`\b(page|site|landing|storefront|front-?end|ui|web interface)\b`)
	namesNonWeb     = regexp.MustCompile(`\b(command-?line|cli|library|module|package|script|api|endpoint|microservice|daemon|parser|converter)\b`)
)

// InferPresetID is "next-app" for an objective that asks for a web app, and "" otherwise. An
// explicit app word always wins; a surface word ("page", "site") loses to a stated non-web
// artifact ("command-line tool", "API").
func InferPresetID(objective string) string {
	text := strings.ToLower(objective)
	if asksToCreate.MatchString(text) && (namesAnApp.MatchString(text) || (namesWebSurface.MatchString(text) && !namesNonWeb.MatchString(text))) {
		return "next-app"
	}
	return ""
}
