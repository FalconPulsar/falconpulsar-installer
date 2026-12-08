package configbackup

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/api"
)

// When the backup's complete bundle is missing or refused, the users are
// created one by one from users.json, which carries no passwords. Core
// refuses an account with no password and one shorter than eight characters,
// so every user failed. The stand-in below answers as Core's create route does.
func TestImportFallbackCreatesUsersCoreAccepts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bundle bool
	}{
		{"the backup has no bundle", false},
		{"Core refuses the bundle", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FP_HOME", t.TempDir())
			files := map[string]string{
				"api/users.json": `{"users":[` +
					`{"id":"1","username":"fixture-admin","email":"","full_name":"","status":"active","mfa_enabled":false,"roles":["admin"]},` +
					`{"id":"2","username":"operator-one","email":"one@example.com","full_name":"Operator One","status":"active","mfa_enabled":false,"roles":["member"]},` +
					`{"id":"3","username":"operator-two","email":"","full_name":"","status":"active","mfa_enabled":false,"roles":[]}]}`,
			}
			if tc.bundle {
				files["api/config-bundle.json"] = `{}`
			}
			archive := writeInspectFixture(t, files, "", FormatVersion)

			existing := map[string]bool{"fixture-admin": true}
			passwords := map[string]string{}
			mustChange := map[string]bool{}
			answer := func(req *http.Request, status int, body string) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			}
			cli := api.New()
			cli.Token = "bootstrap-token"
			cli.HTTP = &http.Client{Transport: importTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/v1/admin/config-bundle":
					return answer(req, 500, `{"error":"refused"}`)
				case "/api/v1/users":
					var u struct {
						Username   string `json:"username"`
						Password   string `json:"password"`
						MustChange bool   `json:"must_change_password"`
					}
					raw, _ := io.ReadAll(req.Body)
					if err := json.Unmarshal(raw, &u); err != nil {
						return answer(req, 400, `{"error":"Invalid JSON body"}`)
					}
					if u.Username == "" || u.Password == "" {
						return answer(req, 400, `{"error":"username and password are required"}`)
					}
					if len(u.Password) < 8 {
						return answer(req, 400, `{"error":"Password must be at least 8 characters"}`)
					}
					if existing[u.Username] {
						return answer(req, 400, `{"error":"Username already exists"}`)
					}
					existing[u.Username] = true
					passwords[u.Username] = u.Password
					mustChange[u.Username] = u.MustChange
					return answer(req, 201, `{}`)
				}
				t.Fatalf("unexpected API call: %s", req.URL.Path)
				return nil, nil
			})}

			summary, err := Import(context.Background(), archive, cli, "fixture-admin", "fixture-password")
			if err != nil {
				t.Fatalf("Import: %v", err)
			}
			st := summary.Sections["users"]
			if st.Created != 2 || st.Skipped != 1 || st.Errors != 0 {
				t.Fatalf("users: created=%d skipped=%d errors=%d %v, want 2, 1, 0", st.Created, st.Skipped, st.Errors, st.ErrorDetails)
			}
			for _, name := range []string{"operator-one", "operator-two"} {
				if len(passwords[name]) < 24 {
					t.Errorf("%s: the password sent has %d characters, want a long random one", name, len(passwords[name]))
				}
				if !mustChange[name] {
					t.Errorf("%s: not marked to change its password", name)
				}
			}
			if passwords["operator-one"] == passwords["operator-two"] {
				t.Error("two accounts were given the same password")
			}
			if got := strings.Join(summary.UsersNeedPassword, ","); got != "operator-one,operator-two" {
				t.Errorf("UsersNeedPassword = %q", got)
			}
			text := summary.HumanReadable()
			raw, _ := json.Marshal(summary)
			for _, name := range []string{"operator-one", "operator-two"} {
				if !strings.Contains(text, "- "+name) {
					t.Errorf("the summary does not name %s:\n%s", name, text)
				}
				if strings.Contains(text, passwords[name]) || strings.Contains(string(raw), passwords[name]) {
					t.Errorf("the summary carries the password made for %s", name)
				}
			}
		})
	}
}

// With the bundle applied the users come back with their own passwords, so
// the one-by-one path must stay out of it.
func TestUserForCreateLeavesTheListEntryAlone(t *testing.T) {
	in := map[string]any{"username": "operator-one", "email": "one@example.com"}
	out, _ := userForCreate(in).(map[string]any)
	if _, has := in["password"]; has {
		t.Error("the entry read from the backup was changed")
	}
	if out["username"] != "operator-one" || out["email"] != "one@example.com" || out["must_change_password"] != true {
		t.Errorf("unexpected body: %v", out["username"])
	}
}

// The menu-bar app and the tray carry their own copies of the import. Each
// must send the same two things for a user and read the same answer.
func TestEveryCopyCreatesUsersTheSameWay(t *testing.T) {
	for name, src := range map[string]string{
		"go":     readImpl(t, "console/internal/configbackup/backup.go"),
		"swift":  readImpl(t, "macos/menu-bar-app/FalconPulsar/ConfigBackup.swift"),
		"csharp": readImpl(t, "windows/tray-app/ConfigBackup.cs"),
	} {
		for _, needle := range []string{`["password"]`, `["must_change_password"] = true`, `"Username already exists"`} {
			if !strings.Contains(src, needle) {
				t.Errorf("%s: the import does not carry %s", name, needle)
			}
		}
	}
}
