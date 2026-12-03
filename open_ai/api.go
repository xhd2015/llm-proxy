package openai

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/xhd2015/less-gen/flags"
	"github.com/xhd2015/llm-proxy/capture"
	"github.com/xhd2015/llm-proxy/commandcode"
	logutil "github.com/xhd2015/llm-proxy/log"
)

const usageLogFile = "usages.log"

const help = `
llm-proxy help to proxy llm requests

Usage: llm-proxy [OPTIONS] [COMMAND]

Options:
  --config FILE                     serve all configured model routes on one listener
  --base-url URL                   base url to proxy
  --model FROM=TO                  remapping models, can be repeated
  --model-alias ALIAS=UPSTREAM     map a friendly client-facing model name to the id the
                                   upstream accepts, can be repeated; e.g.
                                   deepseek-v4-flash=deepseek-v4-flash
  --model-capability MODEL=opt1,opt2
                                   declare per-model capability limits, can be repeated;
                                   opts: no-image (strip image blocks, replace with a text
                                   note so the model still answers on text);
                                   effort-mapping=seen:actual;... (Command Code only:
                                   map output_config.effort to params.reasoning_effort;
                                   actual is low, high, max, drop, or invalid);
                                   adjust-usage-for-dsh (Command Code: emit Anthropic
                                   input_tokens as uncached miss so DSH cache-hit % is disjoint)
  --port PORT                      port to listen on (default: 8080)
  --filter-text-snapshot           filter text snapshot in streaming response:
                                   e.g. {"type":"text","text":" tool...", "snapshot":"A tool..."}
							       a workaround for sst/opencode
  --normalize-anthropic-usage      replace null Anthropic stream usage token counters with 0;
                                   a compatibility workaround for strict clients such as Grok Build
  -v,--verbose                     show verbose info
  --log FILE                       append proxy logs to FILE while keeping terminal logs brief
                                   (rotates hourly; FILE is a symlink to the current segment;
                                   writes are queued and never block a request;
                                   default: /tmp/llm-proxy.log; --log=off disables file logging)
  --log-body MODE                  body lines in the file log: digest (default; bodies over the
                                   limit become size+sha256), full, or off
  --log-body-limit SIZE            bodies at or below SIZE stay verbatim in digest mode
                                   (default: 64KiB)
  --log-buffer SIZE                in-memory queue budget for asynchronous log writes
                                   (default: 4MiB)
  --color                          force color output on
  --no-color                       force color output off (NO_COLOR env also disables in auto)
  --open-ai                        start a local proxy to OpenAI with usage tracking
  --codex                          start a local proxy to Codex's ChatGPT OAuth backend
  --feed-to-grok-cli               drop incompatible Codex keepalive stream events for Grok CLI
  --usages                         show usage summary from the usage log
  --proxy-commandcode              serve an Anthropic Messages proxy backed by your
                                   Command Code subscription (for Grok CLI custom models)
  --commandcode-home DIR           Command Code config dir holding auth.json
                                   (default: ~/.commandcode)
  --commandcode-version VER        X-Command-Code-Version sent upstream
                                   (default: 1.93.6, or the installed cmd CLI version)
  --no-coalesce-thinking           flush every Command Code reasoning-delta
                                   and text-delta (default: coalesce both when
                                   the client sends thinking.display=summarized)
  --proxy-grok                     serve a Responses proxy backed by your
                                   Grok CLI session (cli-chat-proxy.grok.com)
  --grok-home DIR                  Grok config dir holding auth.json
                                   (default: ~/.grok)
  codex-models                    print Codex model configuration (native Codex models merged into the catalog; --no-merge-native to skip); with --config, use configured routes
  commandcode-models              print Grok configuration for Command Code models
  grok-models                     print Grok model configuration; with --config, use configured routes
  lint                            validate a configuration file
  dsh-models                      print Deepseek Harness configuration from --config routes
  model-listing                   print or refresh the configured model listing
  web                             open a local editor for --config with DSH, Codex, and Grok previews

Examples:
   llm-proxy --base-url http://localhost:8081 --model model-alias=actual-model

   llm-proxy doc

   llm-proxy capture --env-commandcode cmd-xhd2015 -p "hello" --yolo --skip-onboarding

   llm-proxy --proxy-commandcode --port 8892

   llm-proxy --proxy-commandcode --port 8892 \
     --model-capability deepseek/deepseek-v4-flash=effort-mapping=low:low;medium:high;high:high;xhigh:high;max:max

   llm-proxy --proxy-grok --port 8893

Run llm-proxy <command> --help for command-specific options.
Run llm-proxy --config FILE <command> --help for configured model output options.
Run llm-proxy capture --help for capture options.
`

type usageRecord struct {
	Time             time.Time `json:"time"`
	Model            string    `json:"model"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	TotalTokens      int       `json:"total_tokens"`
	RequestID        string    `json:"request_id,omitempty"`
}

// Handle dispatches a llm-proxy CLI invocation to the doc subcommand, the
// usage summary, the OpenAI/Codex proxies, or a generic --base-url proxy.
func Handle(args []string) error {
	var configFile string
	var verbose bool
	var openAI bool
	var codex bool
	var showUsages bool
	var baseUrl string
	var modelMappings []string
	var modelAliasEntries []string
	var modelCapabilityEntries []string
	var port string
	var logFile string
	var logBody string
	var logBodyLimit string
	var logBuffer string
	var filterTextSnapshot bool
	var normalizeAnthropicUsage bool
	var feedToGrokCLI bool
	var proxyCommandCode bool
	var commandCodeHome string
	var commandCodeVersion string
	var noCoalesceThinking bool
	var proxyGrok bool
	var grokHome string
	var colorFlag *bool
	var noColorFlag *bool
	args, err := flags.String("--config", &configFile).
		String("--base-url", &baseUrl).
		StringSlice("--model", &modelMappings).
		StringSlice("--model-alias", &modelAliasEntries).
		StringSlice("--model-capability", &modelCapabilityEntries).
		String("--port", &port).
		String("--log", &logFile).
		String("--log-body", &logBody).
		String("--log-body-limit", &logBodyLimit).
		String("--log-buffer", &logBuffer).
		Bool("--filter-text-snapshot", &filterTextSnapshot).
		Bool("--normalize-anthropic-usage", &normalizeAnthropicUsage).
		Bool("--feed-to-grok-cli", &feedToGrokCLI).
		Bool("--proxy-commandcode", &proxyCommandCode).
		String("--commandcode-home", &commandCodeHome).
		String("--commandcode-version", &commandCodeVersion).
		Bool("--no-coalesce-thinking", &noCoalesceThinking).
		Bool("--proxy-grok", &proxyGrok).
		String("--grok-home", &grokHome).
		Bool("--color", &colorFlag).
		Bool("--no-color", &noColorFlag).
		Bool("-v,--verbose", &verbose).
		Bool("--open-ai", &openAI).
		Bool("--codex", &codex).
		Bool("--usages", &showUsages).
		Help("-h,--help", help).
		StopOnFirstArg().
		Parse(args)
	if err != nil {
		return err
	}
	if len(args) > 0 {
		command := args[0]
		commandArgs := args[1:]
		switch command {
		case "web":
			return handleConfigWeb(configFile, commandArgs)
		case "lint":
			return handleConfigLint(configFile, commandArgs, os.Stdout, os.Stderr)
		case "doc":
			return handleDoc(commandArgs)
		case "codex-models":
			if configFile != "" {
				return handleConfigModels(configFile, command, commandArgs)
			}
			return handleCodexModels(commandArgs)
		case "capture":
			return capture.Handle(commandArgs)
		case "commandcode-models":
			return handleCommandCodeModels(commandArgs)
		case "grok-models":
			if configFile != "" {
				return handleConfigModels(configFile, command, commandArgs)
			}
			return handleGrokModels(commandArgs)
		case "dsh-models":
			return handleConfigModels(configFile, command, commandArgs)
		case "model-listing":
			return handleModelListing(configFile, commandArgs)
		default:
			if configFile != "" {
				return fmt.Errorf("unknown --config command: %s", command)
			}
			return fmt.Errorf("unrecognized extra args: %s", strings.Join(args, " "))
		}
	}
	if configFile != "" {
		if openAI || codex || proxyCommandCode || proxyGrok || baseUrl != "" || len(modelMappings) > 0 || len(modelAliasEntries) > 0 || len(modelCapabilityEntries) > 0 || port != "" || logFile != "" || filterTextSnapshot || normalizeAnthropicUsage || feedToGrokCLI || commandCodeHome != "" || commandCodeVersion != "" || noCoalesceThinking || verbose || colorFlag != nil || noColorFlag != nil || showUsages {
			return fmt.Errorf("--config cannot be combined with other server options")
		}
		if len(args) > 0 {
			return fmt.Errorf("unrecognized extra args: %s", strings.Join(args, " "))
		}
		return startConfigProxy(configFile)
	}
	if openAI && codex {
		return fmt.Errorf("--open-ai and --codex cannot be used together")
	}
	if feedToGrokCLI && !codex {
		return fmt.Errorf("--feed-to-grok-cli requires --codex")
	}
	if proxyCommandCode && (openAI || codex || proxyGrok || baseUrl != "") {
		return fmt.Errorf("--proxy-commandcode cannot be combined with --open-ai, --codex, --proxy-grok, or --base-url")
	}
	if !proxyCommandCode && (commandCodeHome != "" || commandCodeVersion != "") {
		return fmt.Errorf("--commandcode-home and --commandcode-version require --proxy-commandcode")
	}
	if noCoalesceThinking && !proxyCommandCode {
		return fmt.Errorf("--no-coalesce-thinking requires --proxy-commandcode")
	}
	if proxyGrok && (openAI || codex || proxyCommandCode || baseUrl != "") {
		return fmt.Errorf("--proxy-grok cannot be combined with --open-ai, --codex, --proxy-commandcode, or --base-url")
	}
	if grokHome != "" && !proxyGrok {
		return fmt.Errorf("--grok-home requires --proxy-grok")
	}
	colorMode, err := colorModeFromFlags(colorFlag, noColorFlag)
	if err != nil {
		return err
	}
	colorEnabled := stderrColorEnabled(colorMode)
	logOptions, err := logutil.OptionsFromFlags(logBody, logBodyLimit, logBuffer)
	if err != nil {
		return err
	}
	logutil.Configure(logOptions)
	logFile, logDefaulted := logutil.ResolveLogFile(logFile)
	if logDefaulted {
		fmt.Fprintln(os.Stderr, grayNotice(colorEnabled, "full proxy log: %s (default; --log=off to disable)", logFile))
	}
	if logFile != "" && logOptions.BodyMode == logutil.BodyDigest {
		fmt.Fprintln(os.Stderr, grayNotice(colorEnabled, "body log: digest (bodies over %s become size+sha256; --log-body=full keeps them)", logutil.FormatBytes(uint64(logOptions.BodyLimit))))
	}
	modelCaps, err := parseModelCapabilities(modelCapabilityEntries)
	if err != nil {
		return err
	}
	modelAliases, err := parseModelMap(modelAliasEntries)
	if err != nil {
		return err
	}
	if showUsages {
		return HandleUsages(args)
	}
	if len(args) > 0 {
		return fmt.Errorf("unrecognized extra args: %s", strings.Join(args, " "))
	}
	if openAI {
		return StartAPIProxy(baseUrl, modelMappings, port, verbose, logFile, modelCaps, colorEnabled)
	}
	if codex {
		return startCodexProxy(baseUrl, modelMappings, port, verbose, logFile, feedToGrokCLI, modelCaps, colorEnabled)
	}
	if proxyCommandCode {
		ccPort, err := commandCodePortNumber(port)
		if err != nil {
			return err
		}
		fullLogger, closeFullLogger, err := logutil.OpenAppend(logFile)
		if err != nil {
			return err
		}
		if closeFullLogger != nil {
			defer closeFullLogger.Close()
		}
		if noCoalesceThinking {
			fmt.Fprintln(os.Stderr, grayNotice(colorEnabled, "thinking_delta and text_delta coalescing disabled"))
		}
		return commandcode.Start(commandcode.Options{
			Home:               commandCodeHome,
			Version:            commandCodeVersion,
			Port:               ccPort,
			Verbose:            verbose,
			Logger:             fullLogger,
			NoCoalesceThinking: noCoalesceThinking,
			EffortByModel:      effortByModelFromCaps(modelCaps),
			AdjustUsageForDSH:  adjustUsageForDSHFromCaps(modelCaps),
		})
	}
	if proxyGrok {
		return startGrokProxy(grokHome, port, logFile)
	}
	if baseUrl == "" {
		return fmt.Errorf("missing --base-url")
	}
	if port == "" {
		port = "8080"
	}

	modelMap, err := parseModelMap(modelMappings)
	if err != nil {
		return err
	}
	// Model aliases are client-facing friendly names that resolve to the id
	// the upstream accepts; they share the same FROM=TO rewrite as --model.
	for alias, upstream := range modelAliases {
		modelMap[alias] = upstream
	}

	target, err := url.Parse(baseUrl)
	if err != nil {
		return fmt.Errorf("invalid --base-url: %w", err)
	}

	fullLogger, closeFullLogger, err := logutil.OpenAppend(logFile)
	if err != nil {
		return err
	}
	if closeFullLogger != nil {
		defer closeFullLogger.Close()
	}

	proxy := newProxyWithOptions(target, modelMap, verbose, proxyOptions{
		filterTextSnapshot:      filterTextSnapshot,
		normalizeAnthropicUsage: normalizeAnthropicUsage,
		fullLogger:              fullLogger,
		modelCapabilities:       modelCaps,
	})

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(w, r)
	})

	addr := ":" + port
	log.Printf("Starting proxy server on %s", addr)
	return http.ListenAndServe(addr, nil)
}

func StartAPIProxy(baseUrl string, modelMappings []string, port string, verbose bool, logFile string, modelCaps map[string]ModelCapability, colorEnabled bool) error {
	if baseUrl == "" {
		baseUrl = "https://api.openai.com"
	}
	if port == "" {
		port = "8080"
	}

	modelMap, err := parseModelMap(modelMappings)
	if err != nil {
		return err
	}

	target, err := url.Parse(baseUrl)
	if err != nil {
		return fmt.Errorf("invalid --base-url: %w", err)
	}

	fullLogger, closeFullLogger, err := logutil.OpenAppend(logFile)
	if err != nil {
		return err
	}
	if closeFullLogger != nil {
		defer closeFullLogger.Close()
	}

	proxy := newProxyWithOptions(target, modelMap, verbose, proxyOptions{
		usageLogFile:      usageLogFile,
		fullLogger:        fullLogger,
		modelCapabilities: modelCaps,
	})

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(w, r)
	})

	addr := "localhost:" + port
	endpoint := fmt.Sprintf("http://%s/v1", addr)
	log.Printf("OpenAI proxy running at %s", endpoint)
	log.Printf("Usage log: %s", usageLogFile)
	fmt.Printf("\nTo use with opencode, configure opencode.json:\n")
	fmt.Printf("  \"provider\": {\n")
	fmt.Printf("    \"openai\": {\n")
	fmt.Printf("      \"models\": {\n")
	fmt.Printf("        \"gpt-4o\": {\n")
	fmt.Printf("          \"name\": \"GPT-4o\"\n")
	fmt.Printf("        }\n")
	fmt.Printf("      },\n")
	fmt.Printf("      \"options\": {\n")
	fmt.Printf("        \"apiKey\": \"<YOUR_OPENAI_API_KEY>\",\n")
	fmt.Printf("        \"baseURL\": \"%s\"\n", endpoint)
	fmt.Printf("      }\n")
	fmt.Printf("    }\n")
	fmt.Printf("  }\n")
	fmt.Printf("\nTo use with codex, add to ~/.codex/config.toml:\n")
	fmt.Printf("  openai_base_url = \"%s\"\n", endpoint)
	fmt.Printf("  # or define a custom provider:\n")
	fmt.Printf("  # [model_providers.llm-proxy]\n")
	fmt.Printf("  # name = \"LLM Proxy\"\n")
	fmt.Printf("  # base_url = \"%s\"\n", endpoint)
	fmt.Printf("  # env_key = \"OPENAI_API_KEY\"\n")
	fmt.Printf("  # wire_api = \"responses\"\n")
	fmt.Printf("\nTemporary Codex verification without editing ~/.codex/config.toml:\n")
	fmt.Printf("  OPENAI_API_KEY=<YOUR_OPENAI_API_KEY> codex exec --ephemeral \\\n")
	fmt.Printf("    -c 'model_provider=\"llm-proxy\"' \\\n")
	fmt.Printf("    -c 'model_providers.llm-proxy.name=\"LLM Proxy\"' \\\n")
	fmt.Printf("    -c 'model_providers.llm-proxy.base_url=\"%s\"' \\\n", endpoint)
	fmt.Printf("    -c 'model_providers.llm-proxy.env_key=\"OPENAI_API_KEY\"' \\\n")
	fmt.Printf("    -c 'model_providers.llm-proxy.wire_api=\"responses\"' \\\n")
	fmt.Printf("    'one word of capital of french'\n\n")
	return http.ListenAndServe(addr, nil)
}

func HandleUsages(args []string) error {
	data, err := os.ReadFile(usageLogFile)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Println("No usage data found.")
			return nil
		}
		return err
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	type modelStats struct {
		promptTokens     int
		completionTokens int
		totalTokens      int
		requestCount     int
	}
	total := &modelStats{}
	byModel := make(map[string]*modelStats)

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec usageRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		total.promptTokens += rec.PromptTokens
		total.completionTokens += rec.CompletionTokens
		total.totalTokens += rec.TotalTokens
		total.requestCount++

		m := byModel[rec.Model]
		if m == nil {
			m = &modelStats{}
			byModel[rec.Model] = m
		}
		m.promptTokens += rec.PromptTokens
		m.completionTokens += rec.CompletionTokens
		m.totalTokens += rec.TotalTokens
		m.requestCount++
	}

	fmt.Println("Usage summary:")
	fmt.Printf("  Total requests: %d\n", total.requestCount)
	fmt.Printf("  Total prompt tokens: %d\n", total.promptTokens)
	fmt.Printf("  Total completion tokens: %d\n", total.completionTokens)
	fmt.Printf("  Total tokens: %d\n", total.totalTokens)
	fmt.Println()
	if len(byModel) > 0 {
		fmt.Println("By model:")
		for model, m := range byModel {
			fmt.Printf("  %s:\n", model)
			fmt.Printf("    Requests: %d\n", m.requestCount)
			fmt.Printf("    Prompt tokens: %d\n", m.promptTokens)
			fmt.Printf("    Completion tokens: %d\n", m.completionTokens)
			fmt.Printf("    Total tokens: %d\n", m.totalTokens)
		}
	}

	return nil
}

func extractUsage(logFile string, body []byte) {
	var data struct {
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
		Model string `json:"model"`
		ID    string `json:"id"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return
	}
	if data.Usage == nil {
		return
	}
	writeUsageRecord(logFile, usageRecord{
		Time:             time.Now(),
		Model:            data.Model,
		PromptTokens:     data.Usage.PromptTokens,
		CompletionTokens: data.Usage.CompletionTokens,
		TotalTokens:      data.Usage.TotalTokens,
		RequestID:        data.ID,
	})
}

func extractStreamingUsage(logFile string, body []byte) {
	lines := strings.Split(string(body), "\n")
	for _, line := range lines {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		jsonData := strings.TrimPrefix(line, "data: ")
		if jsonData == "[DONE]" {
			continue
		}
		var chunk struct {
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
				TotalTokens      int `json:"total_tokens"`
			} `json:"usage"`
			Model string `json:"model"`
		}
		if err := json.Unmarshal([]byte(jsonData), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			writeUsageRecord(logFile, usageRecord{
				Time:             time.Now(),
				Model:            chunk.Model,
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				TotalTokens:      chunk.Usage.TotalTokens,
			})
		}
	}
}

func writeUsageRecord(logFile string, rec usageRecord) {
	data, err := json.Marshal(rec)
	if err != nil {
		log.Printf("Error marshalling usage record: %v", err)
		return
	}
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("Error opening usage log: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprintln(f, string(data))
}
