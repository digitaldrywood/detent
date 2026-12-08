package coordinator_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
)

func TestCoordinatorSpritePoolReplay(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		idle *int
	}{
		{"omitted idle threshold", nil},
		{"explicit idle threshold", new(600)},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := hubfixture.NewDefaultNative(t, hubfixture.Config{
				Conversation: &hubserver.ConversationConfig{
					Enabled:         true,
					Workspace:       t.TempDir(),
					ArchiveContents: &contents{objects: map[string][]byte{}},
				},
			})
			created := f.Hub.Request(t, http.MethodPost, f.Base+"/conversations", hubfixture.AdminToken, map[string]any{"key": "sprite-replay-chat"})
			hubfixture.RequireStatus(t, created, http.StatusCreated)
			var conv conversations.ConversationCreatedResponse
			hubfixture.Decode(t, created, &conv)
			actionsPath := f.Base + "/conversations/" + conv.Conversation.ID + "/actions"

			change := coordinator.SpriteChange{Input: coordinator.SpriteArguments{MinRunners: new(0), MaxRunners: new(0), IdleSeconds: test.idle, ShareIdleCapacity: new(true)}}
			raw, err := json.Marshal(change)
			if err != nil {
				t.Fatal(err)
			}
			action := chat.Action{Kind: "set_sprite_pool", ProjectID: string(f.Project.ID), RequestID: "coordinator-sharing", Arguments: raw, Status: chat.ActionApproved}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, action), http.StatusOK)

			type spritePoolView struct {
				Revision          int64 `json:"revision"`
				IdleSeconds       int   `json:"idle_seconds"`
				ShareIdleCapacity bool  `json:"share_idle_capacity"`
				Placement         struct {
					Mode string `json:"mode"`
				} `json:"placement"`
			}
			var initial spritePoolView
			hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &initial)
			wantIdle := 300
			if test.idle != nil {
				wantIdle = *test.idle
			}
			if initial.Revision != 1 || !initial.ShareIdleCapacity || initial.IdleSeconds != wantIdle {
				t.Fatalf("initial settings: %+v", initial)
			}
			input := map[string]any{"idempotency_key": "later-settings", "revision": 1, "min_runners": 0, "max_runners": 0, "idle_seconds": 900, "share_idle_capacity": false, "placement": map[string]any{"mode": "sprites_only"}}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/sprite-pool", hubfixture.AdminToken, input), http.StatusOK)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, action), http.StatusOK)
			var saved spritePoolView
			hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &saved)
			if saved.Revision != 2 || saved.ShareIdleCapacity || saved.IdleSeconds != 900 || saved.Placement.Mode != "sprites_only" {
				t.Fatalf("replay overwrote later settings: %+v", saved)
			}
			change.Input.ShareIdleCapacity = new(false)
			action.Arguments, err = json.Marshal(change)
			if err != nil {
				t.Fatal(err)
			}
			if resp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, action); resp.Code == http.StatusOK {
				t.Fatalf("reused key accepted changed action input: %s", resp.Body.String())
			}
			action.RequestID = "stale-coordinator-sharing"
			if resp := f.Hub.Request(t, http.MethodPost, actionsPath, hubfixture.AdminToken, action); resp.Code == http.StatusOK {
				t.Fatalf("new command accepted stale revision: %s", resp.Body.String())
			}
		})
	}
}

func TestCoordinatorSpriteArguments(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, tool, arguments string
		valid                 bool
	}{
		{"sandbox", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"isolation_tier":"sandbox"}`, false},
		{"idle sharing", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"share_idle_capacity":true}`, true},
		{"private capacity", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"share_idle_capacity":false}`, true},
		{"invalid sharing", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"share_idle_capacity":"true"}`, false},
		{"null sharing", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"share_idle_capacity":null}`, false},
		{"full access", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"isolation_tier":"native-trusted"}`, true},
		{"invalid access", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"isolation_tier":"user"}`, false},
		{"null access", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"isolation_tier":null}`, false},
		{"status", "get_sprite_pool", `{}`, true},
		{"connector", "set_sprites_token", `{}`, true},
		{"log", "get_sprite_bootstrap_log", `{}`, true},
		{"retry", "scale_up_sprite_pool", `{}`, true},
		{"first runner", "set_sprite_pool", `{"min_runners":1,"max_runners":1,"bootstrap":"true"}`, true},
		{"preserve bootstrap", "set_sprite_pool", `{"min_runners":0,"max_runners":2}`, true},
		{"disable", "set_sprite_pool", `{"min_runners":0,"max_runners":0,"bootstrap":""}`, true},
		{"former project limit", "set_sprite_pool", `{"min_runners":100,"max_runners":100,"idle_seconds":86400}`, true},
		{"smallest idle", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"idle_seconds":30}`, true},
		{"token forbidden", "set_sprites_token", `{"token":"SECRET"}`, false},
		{"foreign project", "get_sprite_pool", `{"project_id":"foreign"}`, false},
		{"log name forbidden", "get_sprite_bootstrap_log", `{"name":"foreign"}`, false},
		{"scale bounds forbidden", "scale_up_sprite_pool", `{"max_runners":1}`, false},
		{"missing floor", "set_sprite_pool", `{"max_runners":1}`, false},
		{"missing ceiling", "set_sprite_pool", `{"min_runners":0}`, false},
		{"negative floor", "set_sprite_pool", `{"min_runners":-1,"max_runners":1}`, false},
		{"inverted bounds", "set_sprite_pool", `{"min_runners":2,"max_runners":1}`, false},
		{"organization ceiling beyond project limit", "set_sprite_pool", `{"min_runners":0,"max_runners":101}`, true},
		{"fraction", "set_sprite_pool", `{"min_runners":0.5,"max_runners":1}`, false},
		{"string bounds", "set_sprite_pool", `{"min_runners":"0","max_runners":1}`, false},
		{"zero idle explicit", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"idle_seconds":0}`, false},
		{"idle too small", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"idle_seconds":29}`, false},
		{"idle too large", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"idle_seconds":86401}`, false},
		{"empty bootstrap", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"bootstrap":""}`, true},
		{"whitespace bootstrap", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"bootstrap":"  "}`, true},
		{"bootstrap too large", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"bootstrap":"` + strings.Repeat("x", 12001) + `"}`, false},
		{"null field", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"bootstrap":null}`, false},
		{"unknown field", "set_sprite_pool", `{"min_runners":0,"max_runners":1,"approve":true}`, false},
		{"unknown tool", "foreign", `{}`, false},
		{"null object", "get_sprite_pool", `null`, false},
		{"empty payload", "get_sprite_pool", ``, false},
		{"array", "get_sprite_pool", `[]`, false},
		{"trailing payload", "get_sprite_pool", `{} {}`, false},
		{"oversized payload", "get_sprite_pool", `{"x":"` + strings.Repeat("x", hubapi.CoordinatorToolArgumentBytes) + `"}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := coordinator.DecodeSpriteArguments(test.tool, json.RawMessage(test.arguments))
			if (err == nil) != test.valid {
				t.Fatalf("validation error=%v, valid=%t", err, test.valid)
			}
			if test.name == "sandbox" && (err == nil || !strings.Contains(coordinator.ToolError(err).Content, "Sandbox on a Fly Sprite needs a passing isolation probe on that runner: update the runner, then switch it to Sandbox once it reports sandbox support.")) {
				t.Fatalf("sandbox rejection = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Fatal("argument error exposed a credential")
			}
		})
	}
}
