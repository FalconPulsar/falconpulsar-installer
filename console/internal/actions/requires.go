package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// What an image needs from the stack around it.
//
// `fp update --apply` runs the installer that is ALREADY on the site, with
// the compose file that installer carries. An image that needs something
// that compose file does not give it (a database service, say) would be
// pulled, started, and fail. So an image says what it needs in a label, and
// the update is refused, before anything is pulled, when this installer does
// not provide it.
//
// Names, not installer version numbers: the image is built before the
// installer release that carries the wiring has a number, and a name cannot
// be compared wrongly ("alpha.9" against "alpha.10").
//
// The limit of this check: an installer older than the first release that
// carries it has no check at all. For those sites the protection is the
// release order (ARCHITECTURE.md, "What an image needs from the stack").

// requiresLabel is the image label holding a comma-separated list of names.
const requiresLabel = "com.falconpulsar.requires"

// stackProvides lists what this installer's compose file gives a service.
// Add a name here in the same change that adds the wiring to
// shared/compose.yml, never before.
var stackProvides = map[string]bool{
	// The database service on every install, a login and a schema for the
	// service, and FP_PG_<SERVICE>_PASSWORD / FP_PG_HOST in its environment.
	// Wired for Command Center and for the AI Engine.
	"postgres": true,
}

// stackWiring is the text each name needs in the compose.yml of the stack on
// this machine. fp can be newer than that file: nothing but the installer
// replaces it, so what this fp's own release provides is not what this stack
// has. An image let through on the strength of the first alone starts with no
// database and stops.
var stackWiring = map[string]string{
	"postgres": "FP_PG_GATEWAY_PASSWORD",
}

// stackLacks lists the names this installer provides and the compose.yml in
// the stack's folder does not carry. A file that cannot be read says nothing:
// the update fails on it by itself.
func stackLacks() map[string]bool {
	body, err := os.ReadFile(filepath.Join(HomeDir(), "compose.yml"))
	if err != nil {
		return nil
	}
	lacks := map[string]bool{}
	for name, text := range stackWiring {
		if !strings.Contains(string(body), text) {
			lacks[name] = true
		}
	}
	return lacks
}

// UnmetRequirement is one component whose published image needs something
// this installer does not set up.
type UnmetRequirement struct {
	Component string   `json:"component"`
	ImageRef  string   `json:"image_ref"`
	Missing   []string `json:"missing"`
}

// parseRequires reads the requirement names out of what
// `docker buildx imagetools inspect --format '{{json .Image}}'` prints: one
// image object, or for a multi-platform image a map of platform to image
// object. The names of every platform are joined; in practice they agree.
func parseRequires(imageJSON []byte) ([]string, error) {
	type image struct {
		Config *struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	var single image
	if err := json.Unmarshal(imageJSON, &single); err != nil {
		return nil, err
	}
	images := []image{single}
	if single.Config == nil {
		var byPlatform map[string]image
		if err := json.Unmarshal(imageJSON, &byPlatform); err != nil {
			return nil, err
		}
		images = images[:0]
		for _, img := range byPlatform {
			images = append(images, img)
		}
	}
	seen := map[string]bool{}
	for _, img := range images {
		if img.Config == nil {
			continue
		}
		for _, name := range strings.Split(img.Config.Labels[requiresLabel], ",") {
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				seen[name] = true
			}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// missingRequirements returns the names this installer does not provide, or
// that the stack on this machine was not given yet.
func missingRequirements(requires []string) []string {
	var missing []string
	lacks := stackLacks()
	for _, name := range requires {
		if !stackProvides[name] || lacks[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

// inspectRemoteImage returns the remote image's configuration as JSON,
// without pulling it. A variable so tests can stand in for the registry.
var inspectRemoteImage = func(ctx context.Context, ref string) ([]byte, error) {
	return dockerCmd(ctx, "buildx", "imagetools", "inspect",
		"--format", "{{json .Image}}", ref).Output()
}

// remoteRequirements returns what the published image at ref needs. An image
// that cannot be read (offline, no access, no such tag) reports nothing: the
// pull that follows fails on the same cause and says so better.
func remoteRequirements(ctx context.Context, ref string) []string {
	out, err := inspectRemoteImage(ctx, ref)
	if err != nil {
		return nil
	}
	names, err := parseRequires(out)
	if err != nil {
		return nil
	}
	return names
}

// CheckImageRequirements looks at the published image of every component of
// this stack and returns those that need something this installer does not
// set up. Empty means the update may go ahead.
func CheckImageRequirements(ctx context.Context) []UnmetRequirement {
	registry := envFromDotEnv("FP_REGISTRY")
	if registry == "" {
		registry = "falconpulsar"
	}
	tag := envFromDotEnv("FP_VERSION")
	if tag == "" {
		tag = "latest"
	}
	var unmet []UnmetRequirement
	hub := &hubProbe{}
	lacking := len(stackLacks()) > 0
	for _, spec := range componentsForCheck() {
		ref := componentImageRef(registry, tag, spec.imageBaseName)
		// The image this component already runs needs nothing new, and
		// reading it would spend downloads (hubdigest.go). Not so on a stack
		// that lacks something: it may already run an image it cannot serve.
		if lacking {
			// asked below
		} else if local, err := localManifestDigest(ctx, spec.containerName, ref); err == nil && local != "" {
			if remote, _ := hub.digest(ctx, ref); remote == local {
				continue
			}
		}
		if missing := missingRequirements(remoteRequirements(ctx, ref)); len(missing) > 0 {
			unmet = append(unmet, UnmetRequirement{Component: spec.displayName, ImageRef: ref, Missing: missing})
		}
	}
	return unmet
}

// UnmetRequirementsMessage is what the operator reads when an update is
// refused. It says that nothing changed, which component, and what to do.
func UnmetRequirementsMessage(unmet []UnmetRequirement) string {
	var b strings.Builder
	b.WriteString("Update stopped. Nothing was changed.\n\n")
	for _, u := range unmet {
		// The names are shown as the image gives them: an installer that
		// knew better words for one would also provide it.
		fmt.Fprintf(&b, "  The new %s image (%s) needs: %s.\n  This installation does not have it yet.\n\n",
			u.Component, u.ImageRef, strings.Join(u.Missing, ", "))
	}
	b.WriteString("Run the current FalconPulsar installer on this machine and choose Upgrade in place.\n")
	b.WriteString("It adds what is missing, brings the new images and keeps your data and settings:\n")
	b.WriteString("  " + installerReleaseURL + "\n")
	return b.String()
}
