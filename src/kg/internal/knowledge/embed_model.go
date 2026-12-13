package knowledge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cortexa-llc/mcp/kglib"
)

// Embedding-model resolution.
//
// Which model writes a graph's vectors is a decision with two properties that
// together rule out every implicit answer:
//
//  1. It decides WHERE THE GRAPH'S TEXT GOES. "text-embedding-3-small" sends
//     every entity name and every observation body to OpenAI under the user's
//     OPENAI_API_KEY; "ollama:..." sends them to a process on the user's own
//     machine. Those are not two settings of one dial, they are two different
//     disclosure decisions.
//  2. Vectors from two models share no coordinate space, so the choice is
//     effectively permanent for a graph: changing it means re-embedding
//     everything (`kg embed --reset`).
//
// The previous behaviour assumed: an unset KNOWLEDGE_EMBED_MODEL meant
// "text-embedding-3-small", so a graph whose vectors had been built locally was
// silently rebuilt through a hosted API the moment someone ran
// `kg embed --reset` with an API key in the environment. Nothing printed the
// switch. That is how this file came to exist.
//
// A REPOSITORY IS NOT A SOURCE. This mirrors the hub-URL doctrine in scope.go
// and for the same reason: `.ai/config.json` travels with a checkout, so
// honouring an embedModel key there would let a repository aim the user's
// ambient OPENAI_API_KEY at a destination the repository chose, and the user's
// graph text would go with it. That is a confused deputy, and it fails by
// succeeding against the wrong host. A repo's value is read for REPORTING only
// — see RepoSuggestedEmbedModel — exactly as RepoSuggestedHubURL is.
const (
	embedModelEnv = "KNOWLEDGE_EMBED_MODEL"
	embedModelKey = "embedModel"
)

// EmbedModelChoice is a resolved model name together with where it came from.
//
// Source exists so commands can say which of several configuration sources
// won. A user who has set one thing and sees another needs to be told which
// file or variable to go and change; "using text-embedding-3-small" alone does
// not answer that.
type EmbedModelChoice struct {
	Model  string
	Source string
}

// EmbedModelRequest is the context a write-path resolution needs.
type EmbedModelRequest struct {
	// Flag is a model named on the command line for this run only.
	Flag string

	// Stored is the model this graph's existing vectors were built with
	// (KGMeta.EmbedModel), or "" when the graph holds no vectors.
	Stored string

	// AIDir is the project's .ai directory. Used ONLY to report a model the
	// repository suggests, never as a source of one. See the file comment.
	AIDir string
}

// ResolveEmbedModelForWrite picks the model that `kg embed` will write with.
//
// Precedence, first hit wins: --model, then $KNOWLEDGE_EMBED_MODEL, then the
// user's own config, then the model this graph's vectors already use. There is
// no final default — an unresolvable request is an error, because every
// possible guess here either ships the user's graph text to a third party or
// silently declines to.
//
// Stored comes LAST, below every explicit source, and that ordering is
// deliberate in both directions. Below the explicit sources, because a user who
// names a model is asking to change one; a stored value that outranked them
// would make the setting unusable. Above the error, because "keep doing what
// this graph already does" is the one inference that discloses nothing new and
// cannot surprise anyone — it is the fix for the silent-switch bug above.
//
// The query path resolves the same question in the OPPOSITE order (see
// resolveEmbedModel in query_embed.go), where the stored model wins over
// everything, because a query vector is only usable in the coordinate space the
// stored vectors already occupy. Both orders are correct; they answer different
// questions. Writing asks "what should these new vectors be?", querying asks
// "what are the existing vectors?".
func ResolveEmbedModelForWrite(req EmbedModelRequest) (EmbedModelChoice, error) {
	if model := strings.TrimSpace(req.Flag); model != "" {
		return EmbedModelChoice{Model: model, Source: "--model"}, nil
	}
	if model := strings.TrimSpace(os.Getenv(embedModelEnv)); model != "" {
		return EmbedModelChoice{Model: model, Source: "$" + embedModelEnv}, nil
	}

	// A config path that cannot be determined is treated as "no user config"
	// rather than a failure: the error at the bottom of this function names
	// KG_HOME, which is the actionable form of the same problem.
	if path, err := UserConfigPath(); err == nil {
		model, err := readConfigKey(path, embedModelKey)
		if err != nil {
			return EmbedModelChoice{}, err
		}
		if model = strings.TrimSpace(model); model != "" {
			return EmbedModelChoice{Model: model, Source: path}, nil
		}
	}

	if model := strings.TrimSpace(req.Stored); model != "" {
		return EmbedModelChoice{
			Model:  model,
			Source: "the model this graph's existing vectors were built with",
		}, nil
	}

	return EmbedModelChoice{}, fmt.Errorf("%s", noEmbedModelMessage(req.AIDir))
}

// noEmbedModelMessage is the error text for an unresolvable model.
//
// It is a function, and a pure one, because it is the entire user-facing
// consequence of the "assume nothing" rule: if it does not name a way out, the
// rule reads as a regression rather than a safeguard. A message built inline in
// a cobra RunE would have no test.
func noEmbedModelMessage(aiDir string) string {
	var b strings.Builder
	b.WriteString("no embedding model configured, and this graph has no vectors to inherit one from\n\n")
	b.WriteString("Pick where your graph's text is allowed to go:\n\n")
	b.WriteString("  kg config set-embed-model ollama:nomic-embed-text   # local; needs a running Ollama\n")
	b.WriteString("  kg config set-embed-model text-embedding-3-small    # hosted; sends your graph\n")
	b.WriteString("                                                     # text to OpenAI under OPENAI_API_KEY\n\n")
	b.WriteString("or set " + embedModelEnv + " for a single run")

	if suggested := RepoSuggestedEmbedModel(aiDir); suggested != "" {
		b.WriteString(fmt.Sprintf(
			".\n\nThis project's .ai/config.json names %q. That is NOT used: a repository\n"+
				"cannot choose where your graph's text is sent, for the same reason it cannot\n"+
				"choose your hub. Run `kg config set-embed-model %s` if you want it.",
			suggested, suggested))
	} else {
		b.WriteString(".")
	}
	return b.String()
}

// EmbedModelSwitchNotice warns that a --reset is about to move a graph from one
// model to another, or returns "" when it is not.
//
// This is the specific event that used to happen in silence. --reset is the one
// path that CAN change models — BatchEmbed's guard refuses to mix coordinate
// spaces, and clearing the vectors removes the evidence that guard relies on —
// so it is also the one path where the change has to be announced.
//
// A pure function rather than a Printf in the command, so the wording is under
// test: the case that matters is a switch away from a local model, and a test
// asserting only "the command succeeded" would pass if this said nothing at all.
//
// The comparison is on resolved identity, not on the two strings, because the
// two sides are not spelled by the same hand. The stamp records the embedder's
// own model name, which ProviderFor has already stripped of its prefix, while
// the resolved side is whatever the user configured — so a graph embedded by
// `kg config set-embed-model ollama:qwen3-embedding:0.6b` stores
// "qwen3-embedding:0.6b" and compares unequal to the very setting that built
// it. A warning whose whole value is that it fires only on a real provider
// change cannot afford to cry wolf over a prefix: once it announces a switch
// that is not happening, it stops being read on the day one is. Both names are
// still DISPLAYED as written, since "ollama:bge-m3 -> text-embedding-3-small"
// says more about what is changing than the trimmed pair does.
func EmbedModelSwitchNotice(stored, resolved string) string {
	stored, resolved = strings.TrimSpace(stored), strings.TrimSpace(resolved)
	if stored == "" || resolved == "" {
		return ""
	}
	storedProvider, storedName := kglib.ProviderFor(stored)
	resolvedProvider, resolvedName := kglib.ProviderFor(resolved)
	if storedProvider == resolvedProvider && storedName == resolvedName {
		return ""
	}
	return fmt.Sprintf(
		"Switching embedding model: %s -> %s\n"+
			"  The existing vectors were built with %s and will be discarded.",
		stored, resolved, stored)
}

// RepoSuggestedEmbedModel returns the model a repository names in
// .ai/config.json.
//
// For reporting only, never as a source. See the file comment, and
// RepoSuggestedHubURL, which this deliberately mirrors.
func RepoSuggestedEmbedModel(aiDir string) string {
	if aiDir == "" {
		return ""
	}
	model, err := readConfigKey(filepath.Join(aiDir, "config.json"), embedModelKey)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(model)
}

// UserEmbedModel returns the model this user has chosen, or "" if none.
func UserEmbedModel() (string, error) {
	path, err := UserConfigPath()
	if err != nil {
		return "", err
	}
	model, err := readConfigKey(path, embedModelKey)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(model), nil
}

// SetUserEmbedModel records this user's embedding model, creating the config if
// needed, and returns the path written.
func SetUserEmbedModel(model string) (string, error) {
	return setUserConfigKey(embedModelKey, model)
}

// readConfigKey reads one string key from a JSON config file, treating a
// missing file or a missing key as "" rather than an error.
//
// A present-but-wrong-typed value IS an error. Silently ignoring
// {"embedModel": 3} would land the user in the "no model configured" error
// while they are looking at a config file that appears to set one.
func readConfigKey(path, key string) (string, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read config %s: %w", path, err)
	}

	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		return "", fmt.Errorf("parse config %s: %w", path, err)
	}
	raw, ok := config[key]
	if !ok {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("parse config %s: %q must be a string: %w", path, key, err)
	}
	return value, nil
}

// setUserConfigKey writes one key into the user-level config, preserving every
// other key in the file.
//
// Read-modify-write, not a fresh object: the file holds the trusted hub as
// well, and SetMeta's history in this repo is a reminder of what a full-row
// replace does to a field its caller did not know about.
func setUserConfigKey(key, value string) (string, error) {
	path, err := UserConfigPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", fmt.Errorf("create config directory: %w", err)
	}

	config := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &config); err != nil {
			return "", fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	config[key] = value
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// NewEmbedderForModel builds an embedder for an explicitly chosen model name.
//
// Deliberately has no empty-model fallback of its own: it delegates to the same
// seam the query path uses, and the choice of model is made by
// ResolveEmbedModelForWrite before anything reaches here. A second place that
// could invent a default is how the first one went unnoticed.
func NewEmbedderForModel(model string) (Embedder, error) {
	return newEmbedderForModel(model)
}

// EmbedModelDisclosure states, in one line, where a model name sends text.
//
// Printed wherever a model is chosen or shown, because the model name alone
// does not tell a reader which side of the line it falls on: "bge-m3" and
// "text-embedding-3-small" look equally innocuous, and only one of them is an
// upload. The provider rule itself lives in kglib.ProviderFor, so this cannot
// disagree with what the embedder actually does.
func EmbedModelDisclosure(model string) string {
	provider, name := kglib.ProviderFor(model)
	if provider.Hosted() {
		return fmt.Sprintf(
			"  → %s is HOSTED: every entity name and observation body is uploaded\n"+
				"    to OpenAI under OPENAI_API_KEY.", name)
	}
	return fmt.Sprintf(
		"  → %s is LOCAL: text goes to Ollama (OLLAMA_HOST, default\n"+
			"    localhost:11434) and stays on this machine.", name)
}

// EmbedModelReport is the body of `kg config show-embed-model`.
//
// A whole function because the report has one trap in it. The model that is
// CONFIGURED and the model that will actually be USED differ whenever
// KNOWLEDGE_EMBED_MODEL is set in the shell, and the disclosure line has to
// describe the latter. An earlier version printed the configured model's
// disclosure above a note about the override, which in the case that matters —
// a local setting overridden by a hosted model — announced "LOCAL: stays on
// this machine" directly above the variable that was about to upload the
// graph. Reporting is not a place for that to be approximately right, and a
// Printf sequence inside a cobra RunE has nowhere to assert it from.
//
// suggested is a repository's value, which is reported and never used.
func EmbedModelReport(configured, env, suggested string) string {
	configured, env = strings.TrimSpace(configured), strings.TrimSpace(env)

	var b strings.Builder
	switch {
	case configured != "" && env != "":
		b.WriteString(fmt.Sprintf("Embedding model: %s\n", configured))
		b.WriteString(fmt.Sprintf("Overridden in this shell by %s: %s\n", "$"+embedModelEnv, env))
	case env != "":
		// Nothing is configured, so there is nothing for the variable to
		// override — it is supplying the model outright. Printing "none
		// configured" above "overridden" contradicted itself, and left the one
		// thing worth saying about this state unsaid: the model is the shell's,
		// not the user's, and goes away with it.
		b.WriteString(fmt.Sprintf("Set in this shell by %s: %s\n", "$"+embedModelEnv, env))
		b.WriteString("Nothing is configured persistently, so this model lasts only as long as\n" +
			"this shell (make it the standing choice with 'kg config set-embed-model <model>')\n")
	case configured != "":
		b.WriteString(fmt.Sprintf("Embedding model: %s\n", configured))
	default:
		b.WriteString("Embedding model: none configured " +
			"(set one with 'kg config set-embed-model <model>')\n")
	}

	effective, from := configured, "configured"
	if env != "" {
		effective, from = env, "$"+embedModelEnv
	}
	if effective != "" {
		b.WriteString(fmt.Sprintf("\nEffective model: %s (from %s)\n", effective, from))
		b.WriteString(EmbedModelDisclosure(effective) + "\n")
	}

	// A graph's existing vectors are a third answer again, and this command was
	// not told which database to open. kg meta reports it per scope.
	b.WriteString("\nWhat the current graph's existing vectors were built with: see 'kg meta'.\n")

	if suggested = strings.TrimSpace(suggested); suggested != "" && suggested != configured {
		b.WriteString(fmt.Sprintf(
			"\nThis project names %s in .ai/config.json, which is NOT used.\n"+
				"A model named by a repository would decide where your graph's text is sent.\n"+
				"If you recognise it: kg config set-embed-model %s\n",
			suggested, suggested))
	}
	return b.String()
}
