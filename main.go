package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	tgbotapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/google/go-github/v94/github"
	"gopkg.in/yaml.v3"
)

// WorkflowsConfig represents the workflows section of the YAML file with default values
type WorkflowsConfig struct {
	Active                             bool   `yaml:"active"`
	ShouldRestartFailed                *bool  `yaml:"should_restart_failed"`
	ShouldReactivateSuspendedWorkflows *bool  `yaml:"should_reactivate_suspended_workflows"`
	Last                               string `yaml:"last"`
	SkipArchive                        *bool  `yaml:"skip_archive"`
	DoMergeOnePrPerDayIfNoActionToday  *bool  `yaml:"do_merge_one_pr_per_day_if_no_action_today"`
}

// SearchConfig represents the searches section of the YAML file with default values
type SearchConfig struct {
	Active                        bool   `yaml:"active"`
	Query                         string `yaml:"query"`
	ShouldAutoApproveIfReviewedBy string `yaml:"should_auto_approve_if_reviewed_by"`
	ShouldAutoApproveIfCreatedBy  string `yaml:"should_auto_approve_if_created_by"`
}

// Config represents the structure of your YAML file with nested workflows
type Config struct {
	GithubLogin    string           `yaml:"github_login"`
	GithubToken    string           `yaml:"github_token"`
	TelegramToken  string           `yaml:"telegram_token"`
	TelegramChatID string           `yaml:"telegram_chat_id"`
	Workflows      *WorkflowsConfig `yaml:"workflows"`
	Searches       *[]SearchConfig  `yaml:"searches"`
}

// boolValue dereferences an optional config flag; an unset flag is false.
func boolValue(value *bool) bool {
	return value != nil && *value
}

// MergeConfig merges the default config with the user config
func MergeConfig(config, defaultConfig *Config) *Config {
	if config.Workflows == nil || defaultConfig == nil || defaultConfig.Workflows == nil {
		return config
	}
	if config.Workflows.ShouldRestartFailed == nil {
		config.Workflows.ShouldRestartFailed = defaultConfig.Workflows.ShouldRestartFailed
	}
	if config.Workflows.ShouldReactivateSuspendedWorkflows == nil {
		config.Workflows.ShouldReactivateSuspendedWorkflows = defaultConfig.Workflows.ShouldReactivateSuspendedWorkflows
	}
	if config.Workflows.Last == "" {
		config.Workflows.Last = defaultConfig.Workflows.Last
	}
	if config.Workflows.SkipArchive == nil {
		config.Workflows.SkipArchive = defaultConfig.Workflows.SkipArchive
	}
	if config.Workflows.DoMergeOnePrPerDayIfNoActionToday == nil {
		config.Workflows.DoMergeOnePrPerDayIfNoActionToday = defaultConfig.Workflows.DoMergeOnePrPerDayIfNoActionToday
	}
	return config
}

// defaultConfig returns the config values applied to every key a user config omits.
func defaultConfig() *Config {
	return &Config{
		Workflows: &WorkflowsConfig{
			ShouldRestartFailed:                new(false),
			ShouldReactivateSuspendedWorkflows: new(true),
			Last:                               "30d",
			SkipArchive:                        new(true),
			DoMergeOnePrPerDayIfNoActionToday:  new(false),
		},
	}
}

// ReadConfig reads the YAML config file and unmarshals it into the Config struct
func ReadConfig(filename string) (*Config, error) {
	file, err := os.Open(filepath.Clean(filename))
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer file.Close()

	decoder := yaml.NewDecoder(file)
	config := &Config{}
	if err := decoder.Decode(config); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	return MergeConfig(config, defaultConfig()), nil
}

// isActive reports whether the workflows section is present and enabled.
func (w *WorkflowsConfig) isActive() bool {
	return w != nil && w.Active
}

// withTelegram adds the Telegram bot and chat to the context when both are configured.
func withTelegram(ctx context.Context, config *Config) context.Context {
	if config.TelegramToken == "" || config.TelegramChatID == "" {
		return ctx
	}
	bot, err := tgbotapi.NewBotAPI(config.TelegramToken)
	if err != nil {
		// A Telegram misconfiguration must not abort the GitHub work.
		log.Printf("telegram: api: %s", redactTelegramError(err, config.TelegramToken))
		return ctx
	}
	ctx = AddAnyArgToContext(ctx, keyBot, bot)
	return AddStringArgToContext(ctx, keyChatID, config.TelegramChatID)
}

// processWorkflows runs the workflows section of the config.
func processWorkflows(ctx context.Context, client *github.Client, login string, workflows *WorkflowsConfig) {
	ctx = AddBoolArgToContext(ctx, keyShouldRestartFailed, boolValue(workflows.ShouldRestartFailed))
	ctx = AddBoolArgToContext(ctx, keyShouldReactivateSuspendedWorkflows, boolValue(workflows.ShouldReactivateSuspendedWorkflows))
	ctx = AddStringArgToContext(ctx, keyLast, workflows.Last)
	ctx = AddBoolArgToContext(ctx, keySkipArchive, boolValue(workflows.SkipArchive))

	if boolValue(workflows.DoMergeOnePrPerDayIfNoActionToday) {
		DoMergeOnePrPerDayIfNoActionToday(ctx, client, login)
	}
	GetWorkflowsStatus(ctx, client, login)
}

// processConfig runs every active section of the config.
func processConfig(ctx context.Context, client *github.Client, config *Config) {
	if config.Workflows.isActive() {
		processWorkflows(ctx, client, config.GithubLogin, config.Workflows)
	}
	if config.Searches == nil {
		return
	}
	for _, search := range *config.Searches {
		if !search.Active {
			continue
		}
		searchCtx := AddStringArgToContext(ctx, keyQuery, search.Query)
		searchCtx = AddStringArgToContext(searchCtx, keyShouldAutoApproveIfReviewedBy, search.ShouldAutoApproveIfReviewedBy)
		searchCtx = AddStringArgToContext(searchCtx, keyShouldAutoApproveIfCreatedBy, search.ShouldAutoApproveIfCreatedBy)
		AutoApprovePullRequests(searchCtx, client)
	}
}

// run validates the config, connects the clients and processes the config.
func run(ctx context.Context, config *Config) error {
	if config.GithubLogin == "" || config.GithubToken == "" {
		log.Println("You must specify a GitHub login and a GitHub token in the config file.")
		return nil
	}
	if config.Workflows.isActive() {
		if _, err := parseDaysNumberFlag(config.Workflows.Last); err != nil {
			return fmt.Errorf("workflows config: %w", err)
		}
	}
	client, err := GetClient(config.GithubToken)
	if err != nil {
		return fmt.Errorf("github: %w", err)
	}
	processConfig(withTelegram(ctx, config), client, config)
	return nil
}

func main() {
	verboseValue := flag.Bool("verbose", true, "verbose mode")
	dryValue := flag.Bool("dry", false, "dry run mode")
	configFile := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	config, err := ReadConfig(*configFile)
	if err != nil {
		log.Fatalf("Error reading config file: %v", err)
	}
	ctx := AddBoolArgToContext(context.Background(), keyVerbose, *verboseValue)
	ctx = AddBoolArgToContext(ctx, keyDry, *dryValue)
	if err := run(ctx, config); err != nil {
		log.Fatalf("Error: %v", err)
	}
}
