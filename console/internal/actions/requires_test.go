package actions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseRequires(t *testing.T) {
	cases := []struct {
		name, json string
		want       []string
		wantErr    bool
	}{
		{"one platform", `{"config":{"Labels":{"com.falconpulsar.requires":"postgres"}}}`, []string{"postgres"}, false},
		{"many platforms", `{"linux/amd64":{"config":{"Labels":{"com.falconpulsar.requires":"postgres"}}},
			"linux/arm64":{"config":{"Labels":{"com.falconpulsar.requires":"postgres"}}}}`, []string{"postgres"}, false},
		{"platforms that differ are joined", `{"linux/amd64":{"config":{"Labels":{"com.falconpulsar.requires":"postgres"}}},
			"linux/arm64":{"config":{"Labels":{"com.falconpulsar.requires":"other"}}}}`, []string{"other", "postgres"}, false},
		{"several names, untidy", `{"config":{"Labels":{"com.falconpulsar.requires":" Postgres , ,queue,postgres"}}}`, []string{"postgres", "queue"}, false},
		{"no such label", `{"config":{"Labels":{"maintainer":"x"}}}`, []string{}, false},
		{"no labels at all", `{"linux/amd64":{"config":{"Env":["A=1"]}}}`, []string{}, false},
		{"an image with no config", `{"linux/amd64":{"architecture":"amd64"}}`, []string{}, false},
		{"not JSON", `ERROR: unauthorized`, nil, true},
		{"JSON of another shape", `["a"]`, nil, true},
	}
	for _, c := range cases {
		got, err := parseRequires([]byte(c.json))
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
			continue
		}
		if !c.wantErr && !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestMissingRequirements(t *testing.T) {
	if got := missingRequirements([]string{"postgres"}); len(got) != 0 {
		t.Errorf("this installer sets up the database, yet reports %v missing", got)
	}
	if got := missingRequirements([]string{"postgres", "queue"}); !reflect.DeepEqual(got, []string{"queue"}) {
		t.Errorf("got %v, want [queue]", got)
	}
	if got := missingRequirements(nil); len(got) != 0 {
		t.Errorf("an image that needs nothing reports %v", got)
	}
}

// What this installer says it provides must be in the compose file it
// carries: a name added to stackProvides without the wiring would let the
// very update through that the check exists to stop.
func TestStackProvidesMatchesCompose(t *testing.T) {
	compose, err := os.ReadFile(filepath.Join("..", "..", "..", "shared", "compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if stackProvides["postgres"] {
		for _, want := range []string{"\n  postgres:\n", "FP_PG_COPILOT_PASSWORD: ", "FP_PG_ENGINE_PASSWORD: ${FP_PG_ENGINE_PASSWORD:-}\n      FP_PG_HOST: postgres", "FP_PG_HOST"} {
			if !strings.Contains(string(compose), want) {
				t.Errorf("stackProvides has postgres, but shared/compose.yml lacks %q", want)
			}
		}
	}
}

// stackWith points FP_HOME at a stack whose .env has the given lines, and
// stands in for the registry.
func stackWith(t *testing.T, env string, images map[string]string) *[]string {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FP_HOME", home)
	var asked []string
	prev := inspectRemoteImage
	inspectRemoteImage = func(_ context.Context, ref string) ([]byte, error) {
		asked = append(asked, ref)
		if body, ok := images[ref]; ok {
			return []byte(body), nil
		}
		return nil, errors.New("manifest unknown")
	}
	t.Cleanup(func() { inspectRemoteImage = prev })
	return &asked
}

const needsQueue = `{"linux/amd64":{"config":{"Labels":{"com.falconpulsar.requires":"postgres,queue"}}}}`
const needsPostgres = `{"linux/amd64":{"config":{"Labels":{"com.falconpulsar.requires":"postgres"}}}}`
const needsNothing = `{"linux/amd64":{"config":{"Labels":{}}}}`

func TestCheckImageRequirements(t *testing.T) {
	t.Run("an image this installer cannot serve is reported, with its own tag", func(t *testing.T) {
		asked := stackWith(t, "FP_REGISTRY=reg.example/fp\nFP_VERSION=1.2.3\nFP_COPILOT_ENABLED=true\nFP_COPILOT_IMAGE_TAG=9.9.9\n",
			map[string]string{
				"reg.example/fp/core:1.2.3":    needsNothing,
				"reg.example/fp/copilot:9.9.9": needsQueue,
			})
		unmet := CheckImageRequirements(context.Background())
		if len(unmet) != 1 || unmet[0].Component != "Command Center" ||
			unmet[0].ImageRef != "reg.example/fp/copilot:9.9.9" || !reflect.DeepEqual(unmet[0].Missing, []string{"queue"}) {
			t.Fatalf("unmet = %+v", unmet)
		}
		if !strings.Contains(strings.Join(*asked, " "), "reg.example/fp/core:1.2.3") {
			t.Errorf("Core was not looked at: %v", *asked)
		}
		msg := UnmetRequirementsMessage(unmet)
		for _, want := range []string{"Nothing was changed", "Command Center", "reg.example/fp/copilot:9.9.9", "queue", installerReleaseURL} {
			if !strings.Contains(msg, want) {
				t.Errorf("the message lacks %q:\n%s", want, msg)
			}
		}
	})
	t.Run("what this installer provides lets the update through", func(t *testing.T) {
		stackWith(t, "FP_COPILOT_ENABLED=true\n", map[string]string{"falconpulsar/copilot:latest": needsPostgres})
		if unmet := CheckImageRequirements(context.Background()); len(unmet) != 0 {
			t.Fatalf("unmet = %+v", unmet)
		}
	})
	t.Run("a component that is not in the stack is not looked at", func(t *testing.T) {
		asked := stackWith(t, "FP_COPILOT_ENABLED=false\n", map[string]string{"falconpulsar/copilot:latest": needsQueue})
		if unmet := CheckImageRequirements(context.Background()); len(unmet) != 0 {
			t.Fatalf("unmet = %+v", unmet)
		}
		if strings.Contains(strings.Join(*asked, " "), "copilot") {
			t.Errorf("Command Center is off, yet its image was looked at: %v", *asked)
		}
	})
	t.Run("a registry that cannot be read stops nothing", func(t *testing.T) {
		stackWith(t, "FP_COPILOT_ENABLED=true\n", nil)
		if unmet := CheckImageRequirements(context.Background()); len(unmet) != 0 {
			t.Fatalf("unmet = %+v", unmet)
		}
	})
}

// The refusal comes before either update path: nothing may be pulled,
// rewritten or restarted.
func TestApplyUpdatesRefusesBeforeChangingAnything(t *testing.T) {
	stackWith(t, "FP_COPILOT_ENABLED=true\n", map[string]string{"falconpulsar/copilot:latest": needsQueue})
	envPath := filepath.Join(os.Getenv("FP_HOME"), ".env")
	before, _ := os.ReadFile(envPath)
	var out, errOut bytes.Buffer
	err := ApplyUpdates(context.Background(), &out, &errOut)
	if err == nil {
		t.Fatal("the update went ahead")
	}
	if out.Len() != 0 {
		t.Errorf("something ran before the refusal: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "Nothing was changed") {
		t.Errorf("stderr = %q", errOut.String())
	}
	if after, _ := os.ReadFile(envPath); !bytes.Equal(before, after) {
		t.Errorf(".env was rewritten:\n%s", after)
	}
}

// An fp newer than the stack's own compose.yml: the update must stop before it
// pulls images that file cannot serve, also when they already run.
func TestAnOldComposeFileStopsTheUpdate(t *testing.T) {
	images := map[string]string{"falconpulsar/ai-gateway:latest": needsPostgres}
	for _, c := range []struct {
		name, compose string
		unmet         int
	}{
		{"from before the database", "services:\n  ai-gateway:\n    image: x\n", 1},
		{"with the database", "services:\n  ai-gateway:\n    environment:\n      FP_PG_GATEWAY_PASSWORD: x\n", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			stackWith(t, "", images)
			if err := os.WriteFile(filepath.Join(os.Getenv("FP_HOME"), "compose.yml"), []byte(c.compose), 0o600); err != nil {
				t.Fatal(err)
			}
			unmet := CheckImageRequirements(context.Background())
			if len(unmet) != c.unmet {
				t.Fatalf("unmet = %+v", unmet)
			}
			if c.unmet > 0 && !strings.Contains(UnmetRequirementsMessage(unmet), "Upgrade in place") {
				t.Error("the message does not say what to run")
			}
			// The check says it too, not only --apply.
			if res := CheckImageUpdates(context.Background()); res.InstallerTooOld != (c.unmet > 0) {
				t.Errorf("fp update: installer too old = %v", res.InstallerTooOld)
			}
		})
	}
	compose, err := os.ReadFile(filepath.Join("..", "..", "..", "shared", "compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range stackWiring {
		if !stackProvides[name] || !strings.Contains(string(compose), text) {
			t.Errorf("stackWiring[%q] = %q is not in shared/compose.yml", name, text)
		}
	}
}
