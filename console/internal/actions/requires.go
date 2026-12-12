package actions

import (
	"context"
	"encoding/json"
	"fmt"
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

// missingRequirements returns the names this installer does not provide.
func missingRequirements(requires []string) []string {
	var missing []string
	for _, name := range requires {
		if !stackProvides[name] {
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
	for _, spec := range componentsForCheck() {
		ref := componentImageRef(registry, tag, spec.imageBaseName)
		// The image this component already runs needs nothing new, and
		// reading it would spend downloads (hubdigest.go).
		if local, err := localManifestDigest(ctx, spec.containerName, ref); err == nil && local != "" {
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
		fmt.Fprintf(&b, "  The new %s image (%s) needs: %s.\n  The installer on this machine does not set that up.\n\n",
			u.Component, u.ImageRef, strings.Join(u.Missing, ", "))
	}
	b.WriteString("Update the FalconPulsar installer first, then run this update again:\n")
	b.WriteString("  " + installerReleaseURL + "\n")
	return b.String()
}
