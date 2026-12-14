package knowledge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeUserConfig points UserConfigPath at a temp dir and writes a config there.
func writeUserConfig(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("KG_HOME", home)
	path := filepath.Join(home, "config.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatalf("write user config: %v", err)
		}
	}
	return path
}

// writeRepoConfig creates an .ai/config.json, as a checked-out repository would.
func writeRepoConfig(t *testing.T, content string) string {
	t.Helper()
	aiDir := filepath.Join(t.TempDir(), ".ai")
	if err := os.MkdirAll(aiDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(aiDir, "config.json"), []byte(content), 0600); err != nil {
		t.Fatalf("write repo config: %v", err)
	}
	return aiDir
}

func TestResolveEmbedModelForWritePrecedence(t *testing.T) {
	tests := []struct {
		name       string
		flag       string
		env        string
		userConfig string
		stored     string
		wantModel  string
		wantSource string
	}{
		{
			name:       "flag beats everything",
			flag:       "ollama:from-flag",
			env:        "ollama:from-env",
			userConfig: `{"embedModel": "ollama:from-config"}`,
			stored:     "ollama:from-store",
			wantModel:  "ollama:from-flag",
			wantSource: "--model",
		},
		{
			name:       "env beats config and store",
			env:        "ollama:from-env",
			userConfig: `{"embedModel": "ollama:from-config"}`,
			stored:     "ollama:from-store",
			wantModel:  "ollama:from-env",
			wantSource: "$KNOWLEDGE_EMBED_MODEL",
		},
		{
			name:       "user config beats the store",
			userConfig: `{"embedModel": "ollama:from-config"}`,
			stored:     "ollama:from-store",
			wantModel:  "ollama:from-config",
			wantSource: "config.json",
		},
		{
			// The fix for the silent-switch bug: with nothing configured, an
			// ordinary re-embed keeps using the model the graph already uses
			// instead of falling back to a hosted default.
			name:       "the stored model is inherited when nothing is configured",
			stored:     "qwen3-embedding:0.6b",
			wantModel:  "qwen3-embedding:0.6b",
			wantSource: "existing vectors",
		},
		{
			name:       "whitespace is not a configured value",
			userConfig: `{"embedModel": "   "}`,
			stored:     "qwen3-embedding:0.6b",
			wantModel:  "qwen3-embedding:0.6b",
			wantSource: "existing vectors",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeUserConfig(t, tt.userConfig)
			t.Setenv("KNOWLEDGE_EMBED_MODEL", tt.env)

			choice, err := ResolveEmbedModelForWrite(EmbedModelRequest{
				Flag:   tt.flag,
				Stored: tt.stored,
			})
			if err != nil {
				t.Fatalf("ResolveEmbedModelForWrite() error = %v", err)
			}
			if choice.Model != tt.wantModel {
				t.Errorf("model = %q, want %q", choice.Model, tt.wantModel)
			}
			// Source is user-facing: it is what tells someone which file or
			// variable to go and change. Asserting it keeps the precedence
			// test from passing on a right answer reached for a wrong reason.
			if !strings.Contains(choice.Source, tt.wantSource) {
				t.Errorf("source = %q, want it to mention %q", choice.Source, tt.wantSource)
			}
		})
	}
}

// TestRepositoryCannotChooseTheEmbedModel is the security property, and it is
// the reason .ai/config.json is read at all.
//
// A repository travels with a checkout and is not the user. A model it named
// would decide where every entity name and observation body in the user's graph
// is sent, aiming the user's ambient OPENAI_API_KEY at the destination. This
// mirrors the hub-URL doctrine in scope.go, where the same shape was already
// found and closed.
func TestRepositoryCannotChooseTheEmbedModel(t *testing.T) {
	writeUserConfig(t, "")
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "")
	aiDir := writeRepoConfig(t, `{"embedModel": "text-embedding-3-small"}`)

	// With no other source, a repo-named model must NOT be resolved — it must
	// be refused, exactly as if the repository had said nothing.
	if choice, err := ResolveEmbedModelForWrite(EmbedModelRequest{AIDir: aiDir}); err == nil {
		t.Fatalf("resolved %q from a repository's config; a repo must never be a source",
			choice.Model)
	}

	// And it must not override what the user or the graph already chose.
	choice, err := ResolveEmbedModelForWrite(EmbedModelRequest{
		Stored: "qwen3-embedding:0.6b",
		AIDir:  aiDir,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if choice.Model != "qwen3-embedding:0.6b" {
		t.Errorf("model = %q, want the stored local model; a repo overrode it", choice.Model)
	}

	// It is still REPORTED, so the user can adopt it deliberately.
	if got := RepoSuggestedEmbedModel(aiDir); got != "text-embedding-3-small" {
		t.Errorf("RepoSuggestedEmbedModel() = %q, want it reported for the user to decide", got)
	}
}

func TestResolveEmbedModelForWriteRefusesToGuess(t *testing.T) {
	writeUserConfig(t, "")
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "")
	// The state the old code treated as "use OpenAI": a key is present and
	// nothing names a model.
	t.Setenv("OPENAI_API_KEY", "sk-test-key")

	_, err := ResolveEmbedModelForWrite(EmbedModelRequest{})
	if err == nil {
		t.Fatal("resolved a model with nothing configured; an API key in the environment is not a choice")
	}

	// The refusal is only an improvement if it says how to proceed. Asserting
	// the text because "returns an error" is also what a broken resolver does.
	msg := err.Error()
	for _, want := range []string{
		"kg config set-embed-model", // the durable fix
		"KNOWLEDGE_EMBED_MODEL",     // the one-run fix
		"ollama:",                   // a local option, named
		"text-embedding-3-small",    // a hosted option, named
		"OpenAI",                    // what hosted means
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error does not mention %q:\n%s", want, msg)
		}
	}
}

func TestNoEmbedModelMessageReportsARepoSuggestion(t *testing.T) {
	plain := noEmbedModelMessage("")
	withRepo := noEmbedModelMessage(writeRepoConfig(t, `{"embedModel": "ollama:bge-m3"}`))

	if !strings.Contains(withRepo, "ollama:bge-m3") {
		t.Errorf("a repo-suggested model is not reported:\n%s", withRepo)
	}
	if !strings.Contains(withRepo, "NOT used") {
		t.Errorf("message does not say the repo's value is unused:\n%s", withRepo)
	}
	if plain == withRepo {
		t.Error("the message is identical with and without a repo suggestion, so it conveys nothing")
	}
}

func TestEmbedModelSwitchNotice(t *testing.T) {
	tests := []struct {
		name, stored, resolved string
		wantNotice             bool
	}{
		{"a switch is announced", "qwen3-embedding:0.6b", "text-embedding-3-small", true},
		{"hosted to local is announced too", "text-embedding-3-small", "ollama:bge-m3", true},
		{"a local switch is announced", "ollama:a", "ollama:b", true},
		{"no switch is silent", "qwen3-embedding:0.6b", "qwen3-embedding:0.6b", false},
		// The stamp holds the embedder's own trimmed model name; the resolved
		// side holds the string the user configured. Same provider, same model,
		// same coordinate space -- nothing is switching, and announcing one
		// here teaches the reader to ignore the notice that matters.
		{"a prefix on the resolved side is not a switch",
			"qwen3-embedding:0.6b", "ollama:qwen3-embedding:0.6b", false},
		{"nor on the stored side",
			"ollama:qwen3-embedding:0.6b", "qwen3-embedding:0.6b", false},
		{"an unembedded graph is silent", "", "text-embedding-3-small", false},
		{"an unresolved model is silent", "qwen3-embedding:0.6b", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notice := EmbedModelSwitchNotice(tt.stored, tt.resolved)
			if (notice != "") != tt.wantNotice {
				t.Fatalf("notice = %q, want notice: %v", notice, tt.wantNotice)
			}
			if !tt.wantNotice {
				return
			}
			// Both names must appear: a notice that says only the new model
			// does not tell the reader what is being discarded.
			if !strings.Contains(notice, tt.stored) || !strings.Contains(notice, tt.resolved) {
				t.Errorf("notice does not name both models: %q", notice)
			}
		})
	}
}

func TestEmbedModelDisclosureDistinguishesHostedFromLocal(t *testing.T) {
	hosted := EmbedModelDisclosure("text-embedding-3-small")
	local := EmbedModelDisclosure("qwen3-embedding:0.6b")

	if !strings.Contains(hosted, "HOSTED") || !strings.Contains(hosted, "OpenAI") {
		t.Errorf("hosted disclosure does not say so: %q", hosted)
	}
	if !strings.Contains(local, "LOCAL") || !strings.Contains(local, "this machine") {
		t.Errorf("local disclosure does not say so: %q", local)
	}
	if hosted == local {
		t.Error("hosted and local read identically, which defeats the point of printing it")
	}
}

func TestSetUserEmbedModelPreservesOtherKeys(t *testing.T) {
	// The user config also holds the trusted hub. A full-row replace here
	// would silently un-trust it — the same defect SetMeta had.
	path := writeUserConfig(t, `{"hub": "https://kg.internal:7411"}`)

	if _, err := SetUserEmbedModel("ollama:bge-m3"); err != nil {
		t.Fatalf("SetUserEmbedModel() error = %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if config["hub"] != "https://kg.internal:7411" {
		t.Errorf("hub = %v, want it preserved", config["hub"])
	}
	if config["embedModel"] != "ollama:bge-m3" {
		t.Errorf("embedModel = %v", config["embedModel"])
	}

	got, err := UserEmbedModel()
	if err != nil {
		t.Fatalf("UserEmbedModel() error = %v", err)
	}
	if got != "ollama:bge-m3" {
		t.Errorf("UserEmbedModel() = %q", got)
	}
}

func TestReadConfigKey(t *testing.T) {
	dir := t.TempDir()

	t.Run("a missing file is not an error", func(t *testing.T) {
		got, err := readConfigKey(filepath.Join(dir, "absent.json"), "embedModel")
		if err != nil || got != "" {
			t.Errorf("got (%q, %v), want (\"\", nil)", got, err)
		}
	})

	t.Run("a missing key is not an error", func(t *testing.T) {
		path := filepath.Join(dir, "other.json")
		os.WriteFile(path, []byte(`{"hub": "https://x"}`), 0600)
		got, err := readConfigKey(path, "embedModel")
		if err != nil || got != "" {
			t.Errorf("got (%q, %v), want (\"\", nil)", got, err)
		}
	})

	t.Run("a wrong-typed value IS an error", func(t *testing.T) {
		// Silently ignoring this would send the user to "no model configured"
		// while they are looking at a file that appears to set one.
		path := filepath.Join(dir, "typed.json")
		os.WriteFile(path, []byte(`{"embedModel": 3}`), 0600)
		_, err := readConfigKey(path, "embedModel")
		if err == nil {
			t.Fatal("a numeric embedModel was accepted silently")
		}
		if !strings.Contains(err.Error(), "must be a string") {
			t.Errorf("error does not explain the problem: %v", err)
		}
	})

	t.Run("malformed json is an error naming the file", func(t *testing.T) {
		path := filepath.Join(dir, "broken.json")
		os.WriteFile(path, []byte(`{nope`), 0600)
		_, err := readConfigKey(path, "embedModel")
		if err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("error = %v, want it to name %s", err, path)
		}
	})
}

// TestEmbedModelReportDisclosesTheEffectiveModel is the case the inline
// version of this report got wrong: a LOCAL configured model overridden by a
// HOSTED one in the shell. The disclosure must describe what will actually
// happen, not what was configured.
func TestEmbedModelReportDisclosesTheEffectiveModel(t *testing.T) {
	report := EmbedModelReport("ollama:bge-m3", "text-embedding-3-small", "")

	if !strings.Contains(report, "HOSTED") {
		t.Errorf("report does not disclose that the EFFECTIVE model uploads:\n%s", report)
	}
	if strings.Contains(report, "LOCAL") {
		t.Errorf("report describes the overridden model as local, which is the trap:\n%s", report)
	}
	// Both must still be visible — the user needs to know what is overriding what.
	for _, want := range []string{"ollama:bge-m3", "text-embedding-3-small", "$KNOWLEDGE_EMBED_MODEL"} {
		if !strings.Contains(report, want) {
			t.Errorf("report omits %q:\n%s", want, report)
		}
	}
}

func TestEmbedModelReport(t *testing.T) {
	t.Run("nothing configured says how to configure", func(t *testing.T) {
		report := EmbedModelReport("", "", "")
		if !strings.Contains(report, "none configured") ||
			!strings.Contains(report, "kg config set-embed-model") {
			t.Errorf("unhelpful report:\n%s", report)
		}
		// With no model from anywhere there is nothing to disclose, and
		// claiming either provider would be wrong.
		if strings.Contains(report, "HOSTED") || strings.Contains(report, "LOCAL") {
			t.Errorf("report discloses a provider it has not got:\n%s", report)
		}
	})

	t.Run("an environment model with nothing configured is not an override", func(t *testing.T) {
		report := EmbedModelReport("", "text-embedding-3-small", "")

		// Nothing was configured, so there is nothing to override -- the
		// variable is supplying the model outright, and the old wording put
		// "Overridden in this shell" directly under "none configured".
		if strings.Contains(report, "Overridden") {
			t.Errorf("report claims an override with nothing configured:\n%s", report)
		}
		if !strings.Contains(report, "Set in this shell by $KNOWLEDGE_EMBED_MODEL") {
			t.Errorf("report does not say the shell supplied the model:\n%s", report)
		}
		// And it must still say that nothing persists, with the way to fix it.
		if !strings.Contains(report, "kg config set-embed-model") {
			t.Errorf("report does not say how to make the choice persistent:\n%s", report)
		}
		if !strings.Contains(report, "Effective model: text-embedding-3-small (from $KNOWLEDGE_EMBED_MODEL)") {
			t.Errorf("report does not name the effective model and its source:\n%s", report)
		}
	})

	t.Run("a configured model with no override discloses itself", func(t *testing.T) {
		report := EmbedModelReport("text-embedding-3-small", "", "")
		if !strings.Contains(report, "HOSTED") || !strings.Contains(report, "from configured") {
			t.Errorf("report:\n%s", report)
		}
	})

	t.Run("a repo suggestion is reported as unused", func(t *testing.T) {
		report := EmbedModelReport("ollama:bge-m3", "", "text-embedding-3-small")
		if !strings.Contains(report, "NOT used") {
			t.Errorf("report does not say the repo's model is unused:\n%s", report)
		}
		// And it must not be presented as the effective model.
		if strings.Contains(report, "Effective model: text-embedding-3-small") {
			t.Errorf("a repo's model was reported as effective:\n%s", report)
		}
	})

	t.Run("a repo echoing the configured model is not nagged about", func(t *testing.T) {
		report := EmbedModelReport("ollama:bge-m3", "", "ollama:bge-m3")
		if strings.Contains(report, "NOT used") {
			t.Errorf("warned about a repo that agrees with the user's own choice:\n%s", report)
		}
	})
}

// The mirror of TestSetUserEmbedModelPreservesOtherKeys, and the reason both
// exist now that one read-modify-write serves both settings.
//
// SetUserHubURL used to carry its own copy. Folding it into setUserConfigKey
// removed the duplication and, with it, the independence: a regression in the
// shared helper now reaches the hub and the embed model at once. These two
// tests are what makes that trade safe to have made.
func TestSetUserHubURLPreservesOtherKeys(t *testing.T) {
	writeUserConfig(t, `{"embedModel": "ollama:qwen3-embedding:0.6b"}`)

	path, err := SetUserHubURL("https://kg.internal:7411")
	if err != nil {
		t.Fatalf("SetUserHubURL: %v", err)
	}

	model, err := readConfigKey(path, embedModelKey)
	if err != nil {
		t.Fatalf("readConfigKey(%s): %v", embedModelKey, err)
	}
	if model != "ollama:qwen3-embedding:0.6b" {
		t.Errorf("embedModel = %q after setting the hub, want it preserved: a full-row "+
			"replace here silently moves the graph's text to another provider", model)
	}
	hub, err := readConfigKey(path, hubKey)
	if err != nil {
		t.Fatalf("readConfigKey(%s): %v", hubKey, err)
	}
	if hub != "https://kg.internal:7411" {
		t.Errorf("hub = %q, want the value just written", hub)
	}
}

// Both settings survive being written one after the other, in either order.
// Each write reads the file back, so an ordering bug in the shared helper
// would drop whichever was written first.
func TestUserConfigHoldsBothSettingsAtOnce(t *testing.T) {
	for _, order := range []struct {
		name  string
		first func() (string, error)
		then  func() (string, error)
	}{
		{"hub then model",
			func() (string, error) { return SetUserHubURL("https://kg.internal:7411") },
			func() (string, error) { return SetUserEmbedModel("ollama:bge-m3") }},
		{"model then hub",
			func() (string, error) { return SetUserEmbedModel("ollama:bge-m3") },
			func() (string, error) { return SetUserHubURL("https://kg.internal:7411") }},
	} {
		t.Run(order.name, func(t *testing.T) {
			writeUserConfig(t, `{}`)
			if _, err := order.first(); err != nil {
				t.Fatalf("first write: %v", err)
			}
			path, err := order.then()
			if err != nil {
				t.Fatalf("second write: %v", err)
			}
			hub, err := readConfigKey(path, hubKey)
			if err != nil {
				t.Fatalf("readConfigKey(hub): %v", err)
			}
			model, err := readConfigKey(path, embedModelKey)
			if err != nil {
				t.Fatalf("readConfigKey(embedModel): %v", err)
			}
			if hub != "https://kg.internal:7411" || model != "ollama:bge-m3" {
				t.Errorf("hub = %q, embedModel = %q; both must survive", hub, model)
			}
		})
	}
}
