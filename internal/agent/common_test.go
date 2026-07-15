package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/x/vcr"
	"github.com/admAgent/admAgent/internal/agent/prompt"
	"github.com/admAgent/admAgent/internal/agent/tools"
	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/csync"
	"github.com/admAgent/admAgent/internal/db"
	"github.com/admAgent/admAgent/internal/filetracker"
	"github.com/admAgent/admAgent/internal/history"
	"github.com/admAgent/admAgent/internal/llm"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
	"github.com/admAgent/admAgent/internal/lsp"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/admAgent/admAgent/internal/permission"
	"github.com/admAgent/admAgent/internal/session"
	"github.com/stretchr/testify/require"

	_ "github.com/joho/godotenv/autoload"
)

// fakeEnv is an environment for testing.
type fakeEnv struct {
	workingDir  string
	sessions    session.Service
	messages    message.Service
	queries     *db.Queries
	permissions permission.Service
	history     history.Service
	filetracker *filetracker.Service
	lspClients  *csync.Map[string, *lsp.Client]
}

type builderFunc func(t *testing.T, r *vcr.Recorder) (llm.ModelRunner, error)

type modelPair struct {
	name       string
	largeModel builderFunc
	smallModel builderFunc
}

func hyperBuilder(model string) builderFunc {
	return func(t *testing.T, r *vcr.Recorder) (llm.ModelRunner, error) {
		apiKey := os.Getenv("ADMAGENT_HYPER_API_KEY")
		return llm.New("https://hyper.charm.land/v1", apiKey, llm.WithHTTPClient(&http.Client{Transport: r})), nil
	}
}

func testEnv(t *testing.T) fakeEnv {
	workingDir := filepath.Join("/tmp/admAgent-test/", t.Name())
	os.RemoveAll(workingDir)

	err := os.MkdirAll(workingDir, 0o755)
	require.NoError(t, err)

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)

	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)

	permissions := permission.NewPermissionService(workingDir, true, []string{})
	history := history.NewService(q, conn)
	filetrackerService := filetracker.NewService(q)
	lspClients := csync.NewMap[string, *lsp.Client]()

	t.Cleanup(func() {
		conn.Close()
		os.RemoveAll(workingDir)
	})

	return fakeEnv{
		workingDir,
		sessions,
		messages,
		q,
		permissions,
		history,
		&filetrackerService,
		lspClients,
	}
}

// testSessionAgent wires a scripted model (an llm.ModelRunner fake or a real
// *llm.Client) directly as Model.Client, so the same native agent loop used in
// production is exercised in tests without a fantasy.LanguageModel adapter.

func testSessionAgent(env fakeEnv, large, small llm.ModelRunner, systemPrompt string, tools ...fantasy.AgentTool) SessionAgent {
	largeModel := Model{
		Client: large,
		ModelInfo: config.ModelInfo{
			ContextWindow:    200000,
			DefaultMaxTokens: 10000,
		},
	}
	smallModel := Model{
		Client: small,
		ModelInfo: config.ModelInfo{
			ContextWindow:    200000,
			DefaultMaxTokens: 10000,
		},
	}
	// Narrative-stop retry is a recovery mechanism for local/small models that
	// "narrate and stop" instead of acting on a task. The test mocks here
	// return a plain text-only stop, which would trip the retry and pollute
	// cancel/queue/run-complete semantics tests with extra assistant turns, so
	// disable it for every agent built on testSessionAgent.
	agent := NewSessionAgent(SessionAgentOptions{
		LargeModel:                largeModel,
		SmallModel:                smallModel,
		SystemPrompt:              systemPrompt,
		IsYolo:                    true,
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		Tools:                     tools,
		DisableNarrativeStopRetry: true,
	})
	return agent
}

func coderAgent(r *vcr.Recorder, env fakeEnv, large, small llm.ModelRunner) (SessionAgent, error) {
	fixedTime := func() time.Time {
		t, _ := time.Parse("1/2/2006", "1/1/2025")
		return t
	}
	prompt, err := coderPrompt(
		prompt.WithTimeFunc(fixedTime),
		prompt.WithPlatform("linux"),
		prompt.WithWorkingDir(filepath.ToSlash(env.workingDir)),
	)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Init(env.workingDir, "", false)
	if err != nil {
		return nil, err
	}

	// NOTE(@andreynering): Set a fixed config to ensure cassettes match
	// independently of user config on `$HOME/.config/admAgent/admAgent.json`.
	cfg.Config().Options.Attribution = &config.Attribution{
		TrailerStyle:  "co-authored-by",
		GeneratedWith: true,
	}

	// Clear some fields to avoid issues with VCR cassette matching.
	cfg.Config().Options.SkillsPaths = nil
	cfg.Config().Options.DisabledSkills = []string{"admAgent-config"}
	cfg.Config().Options.ContextPaths = nil
	cfg.Config().Options.GlobalContextPaths = nil
	cfg.Config().LSP = nil

	// large/small are now llm.ModelRunner fakes or a real *llm.Client; they do
	// not expose provider/model metadata, so supply placeholders for the
	// system-prompt build. (This path is an integration test skipped on Windows.)
	const provider = "openai"
	const modelID = "test-model"
	systemPrompt, err := prompt.Build(context.TODO(), provider, modelID, cfg)
	if err != nil {
		return nil, err
	}

	// Get the model name for the bash tool
	modelName := modelID
	if model := cfg.Config().GetModel(provider, modelID); model != nil {
		modelName = model.Name
	}

	allTools := []fantasy.AgentTool{
		tools.NewBashTool(env.permissions, env.workingDir, cfg.Config().Options.Attribution, modelName),
		tools.NewDownloadTool(env.permissions, env.workingDir, r.GetDefaultClient()),
		tools.NewEditTool(nil, env.permissions, env.history, *env.filetracker, env.workingDir),
		tools.NewMultiEditTool(nil, env.permissions, env.history, *env.filetracker, env.workingDir),
		tools.NewFetchTool(env.permissions, env.workingDir, r.GetDefaultClient()),
		tools.NewGlobTool(env.workingDir, cfg.Config().Tools.Glob),
		tools.NewGrepTool(env.workingDir, cfg.Config().Tools.Grep),
		tools.NewLsTool(env.permissions, env.workingDir, cfg.Config().Tools.Ls),
		tools.NewSourcegraphTool(r.GetDefaultClient()),
		tools.NewViewTool(nil, env.permissions, *env.filetracker, nil, env.workingDir),
		tools.NewWriteTool(nil, env.permissions, env.history, *env.filetracker, env.workingDir),
	}

	return testSessionAgent(env, large, small, systemPrompt, allTools...), nil
}

// createSimpleGoProject creates a simple Go project structure in the given directory.
// It creates a go.mod file and a main.go file with a basic hello world program.
func createSimpleGoProject(t *testing.T, dir string) {
	goMod := `module example.com/testproject

go 1.23
`
	err := os.WriteFile(dir+"/go.mod", []byte(goMod), 0o644)
	require.NoError(t, err)

	mainGo := `package main

import "fmt"

func main() {
	fmt.Println("Hello, World!")
}
`
	err = os.WriteFile(dir+"/main.go", []byte(mainGo), 0o644)
	require.NoError(t, err)
}
