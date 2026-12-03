package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Flags is what the command line says about a sandbox session.
type Flags struct {
	// Image is --image: the id of the preset an E2B sandbox is made from.
	Image string
	// DockerImage is --docker-image: the image a Docker sandbox is made from.
	DockerImage string
	// SandboxMinutes is --sandbox-minutes: how long the sandbox may live, held to between 1
	// and 60. Zero means the default, DefaultSandboxMinutes.
	SandboxMinutes int
}

// DefaultSandboxMinutes is a sandbox's lifetime when --sandbox-minutes is not given.
const DefaultSandboxMinutes = 30

// FromEnv builds the provider for `--sandbox docker` or `--sandbox e2b` from the settings the
// TypeScript engine reads, and the request a new session's sandbox is created with. get reads one
// setting or environment variable and returns "" for one that is not set.
//
// Docker reads DOCKER_CODING_IMAGE (after --docker-image, before DefaultDockerImage) and
// DOCKER_ALLOW_INTERNET. E2B reads E2B_API_KEY, E2B_CODING_TEMPLATE (after --image, before the
// "base" template), E2B_BROWSER_TEMPLATE, E2B_DATA_TEMPLATE, E2B_ALLOW_INTERNET, and the three the
// E2B SDK itself reads: E2B_DOMAIN, E2B_API_URL and E2B_SANDBOX_URL.
func FromEnv(kind string, get func(string) string, flags Flags) (Provider, Request, error) {
	setting := func(name string) string { return strings.TrimSpace(get(name)) }
	minutes := flags.SandboxMinutes
	if minutes == 0 {
		minutes = DefaultSandboxMinutes
	}
	minutes = max(1, min(minutes, 60))
	request := Request{
		TaskID:     "archymedes_" + strconv.FormatInt(time.Now().UnixMilli(), 10),
		Template:   "coding",
		MaxRuntime: time.Duration(minutes) * time.Minute,
	}

	switch kind {
	case "docker":
		image := strings.TrimSpace(flags.DockerImage)
		if image == "" {
			image = setting("DOCKER_CODING_IMAGE")
		}
		if image == "" {
			image = DefaultDockerImage
		}
		provider, err := NewDocker(DockerOptions{Image: image, AllowInternet: setting("DOCKER_ALLOW_INTERNET") == "true"})
		if err != nil {
			return nil, Request{}, errors.New("could not start a Docker sandbox. Pass --docker-image or set DOCKER_CODING_IMAGE")
		}
		return provider, request, nil

	case "e2b":
		key := setting("E2B_API_KEY")
		if key == "" {
			return nil, Request{}, errors.New("remote sandboxes need E2B. Set E2B_API_KEY (and E2B_CODING_TEMPLATE for a custom image)")
		}
		coding := setting("E2B_CODING_TEMPLATE")
		if strings.TrimSpace(flags.Image) != "" {
			coding = FindPreset(strings.TrimSpace(flags.Image)).TemplateAlias
		}
		if coding == "" {
			coding = FindPreset(DefaultPresetID).TemplateAlias
		}
		templates := map[string]string{"coding": coding, "browser": coding, "data": coding}
		if browser := setting("E2B_BROWSER_TEMPLATE"); browser != "" {
			templates["browser"] = browser
		}
		if data := setting("E2B_DATA_TEMPLATE"); data != "" {
			templates["data"] = data
		}
		options := E2BOptions{
			APIKey:        key,
			Templates:     templates,
			AllowInternet: setting("E2B_ALLOW_INTERNET") == "true",
			APIURL:        setting("E2B_API_URL"),
			Domain:        setting("E2B_DOMAIN"),
		}
		if base := setting("E2B_SANDBOX_URL"); base != "" {
			options.EnvdURL = func(string, int) string { return base }
		}
		provider, err := NewE2B(options)
		if err != nil {
			return nil, Request{}, err
		}
		return provider, request, nil
	}
	return nil, Request{}, fmt.Errorf("no sandbox provider is called %q: it is docker or e2b", kind)
}

// Start creates the session's sandbox and words a failure the way the TypeScript engine does:
// Docker missing, its daemon not running and an image that cannot be pulled all arrive here.
func Start(ctx context.Context, provider Provider, request Request) (id string, err error) {
	id, err = provider.Create(ctx, request)
	if err == nil {
		return id, nil
	}
	if provider.Kind() == "docker" {
		return "", fmt.Errorf("Docker could not start: %w. Check that Docker is installed and running, and that the image exists", err)
	}
	return "", fmt.Errorf("E2B could not start: %w", err)
}
