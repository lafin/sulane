package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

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
	// Repos limits the section to these "owner/repo" names; empty means every repository of the user and their organizations.
	Repos                             []string `yaml:"repos"`
	SkipArchive                       *bool    `yaml:"skip_archive"`
	DoMergeOnePrPerDayIfNoActionToday *bool    `yaml:"do_merge_one_pr_per_day_if_no_action_today"`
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

// withTelegram adds a Telegram bot connector and chat to the context when both are configured.
func withTelegram(ctx context.Context, config *Config) context.Context {
	if config.TelegramToken == "" || config.TelegramChatID == "" {
		return ctx
	}
	// Connecting calls getMe and may block, so it waits for the first message; a pass with nothing to send stays offline.
	connect := sync.OnceValue(func() *tgbotapi.BotAPI {
		bot, err := tgbotapi.NewBotAPIWithOptions(config.TelegramToken, tgbotapi.WithHTTPClient(&http.Client{Timeout: 30 * time.Second}))
		if err != nil {
			// A Telegram misconfiguration must not abort the GitHub work.
			log.Printf("telegram: api: %s", redactTelegramError(err, config.TelegramToken))
			return nil
		}
		return bot
	})
	ctx = AddAnyArgToContext(ctx, keyBot, connect)
	return AddStringArgToContext(ctx, keyChatID, config.TelegramChatID)
}

// processWorkflows runs the workflows section of the config.
func processWorkflows(ctx context.Context, client *github.Client, login string, workflows *WorkflowsConfig) {
	ctx = AddBoolArgToContext(ctx, keyShouldRestartFailed, boolValue(workflows.ShouldRestartFailed))
	ctx = AddBoolArgToContext(ctx, keyShouldReactivateSuspendedWorkflows, boolValue(workflows.ShouldReactivateSuspendedWorkflows))
	ctx = AddStringArgToContext(ctx, keyLast, workflows.Last)
	ctx = AddAnyArgToContext(ctx, keyRepos, workflows.Repos)
	ctx = AddBoolArgToContext(ctx, keySkipArchive, boolValue(workflows.SkipArchive))

	if boolValue(workflows.DoMergeOnePrPerDayIfNoActionToday) {
		DoMergeOnePrPerDayIfNoActionToday(ctx, client, login)
	}
	GetWorkflowsStatus(ctx, client, login)
}

// processConfig runs every active section of the config.
func processConfig(ctx context.Context, client *github.Client, config *Config) {
	ctx = AddStringArgToContext(ctx, keyLogin, config.GithubLogin)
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

// minWatchInterval keeps -watch at the shortest interval GitHub asks pollers to respect.
const minWatchInterval = time.Minute

// validateConfig rejects a config or a watch interval that cannot be processed safely; interval is 0 for a single run.
func validateConfig(config *Config, interval time.Duration) error {
	if interval != 0 && interval < minWatchInterval {
		return fmt.Errorf("-watch %s: the interval must be at least %s", interval, minWatchInterval)
	}
	if !config.Workflows.isActive() {
		return nil
	}
	if _, err := parseDaysNumberFlag(config.Workflows.Last); err != nil {
		return fmt.Errorf("workflows config: %w", err)
	}
	for _, fullName := range config.Workflows.Repos {
		if _, _, ok := splitRepo(fullName); !ok {
			return fmt.Errorf("workflows config: repository %q must look like owner/repo", fullName)
		}
	}
	if interval != 0 && len(config.Workflows.Repos) == 0 {
		return errors.New("workflows config: -watch needs a repos list")
	}
	return nil
}

// watch calls pass now and then every interval until ctx is done. Passes never overlap: a slow one delays the next.
func watch(ctx context.Context, interval time.Duration, pass func()) {
	ticks := time.Tick(interval)
	for ctx.Err() == nil {
		pass()
		select {
		case <-ctx.Done():
		case <-ticks:
		}
	}
}

// process processes the config once, or every interval when interval is not 0, and calls afterPass after each pass.
func process(ctx context.Context, client *github.Client, config *Config, interval time.Duration, afterPass func()) {
	pass := func() {
		// Every pass gets a fresh Telegram connector, so an outage does not silence a watcher for good.
		processConfig(withTelegram(ctx, config), client, config)
		afterPass()
	}
	if interval == 0 {
		pass()
		return
	}
	if config.Workflows.isActive() && boolValue(config.Workflows.DoMergeOnePrPerDayIfNoActionToday) {
		// A watcher would merge right after midnight, before the user had a chance to be active, and again while the
		// activity feed still lags behind the first merge.
		log.Println("do_merge_one_pr_per_day_if_no_action_today is ignored with -watch: schedule a separate run without it")
		config.Workflows.DoMergeOnePrPerDayIfNoActionToday = new(false)
	}
	watch(ctx, interval, pass)
}

// run validates the config and processes it once, or every interval when interval is not 0.
func run(ctx context.Context, config *Config, interval time.Duration) error {
	if config.GithubLogin == "" || config.GithubToken == "" {
		log.Println("You must specify a GitHub login and a GitHub token in the config file.")
		return nil
	}
	if err := validateConfig(config, interval); err != nil {
		return err
	}
	cache := newETagTransport(newRefusalTransport(newTransport()))
	client, err := GetClient(config.GithubToken, cache)
	if err != nil {
		return fmt.Errorf("github: %w", err)
	}
	if err := checkLogin(ctx, client, config.GithubLogin); err != nil {
		return fmt.Errorf("github: %w", err)
	}
	process(ctx, client, config, interval, cache.prune)
	return nil
}

func main() {
	verboseValue := flag.Bool("verbose", true, "verbose mode")
	dryValue := flag.Bool("dry", false, "dry run mode")
	configFile := flag.String("config", "config.yaml", "path to config file")
	watchValue := flag.Duration("watch", 0, "keep running and check again at this interval, at least 1m (default: check once and exit)")
	flag.Parse()

	config, err := ReadConfig(*configFile)
	if err != nil {
		log.Fatalf("Error reading config file: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal kills the process
	ctx = AddBoolArgToContext(ctx, keyVerbose, *verboseValue)
	ctx = AddBoolArgToContext(ctx, keyDry, *dryValue)
	if err := run(ctx, config, *watchValue); err != nil {
		log.Fatalf("Error: %v", err)
	}
}
