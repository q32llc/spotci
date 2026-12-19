package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/q32llc/spotci/internal/cost"
)

type Config struct {
	OperatorPrincipal                                                                                                                            string
	RuntimeProvider                                                                                                                              string
	WorkerProvider                                                                                                                               string
	Mode, Project, Region, Pool, Org, Repository, AppID, PrivateKeyFile, WebhookSecretFile, ControllerURL, Queue, TaskSA, WorkerSA, APISA, MCPSA string
	OperatorEmail                                                                                                                                string
	MaxCapacity                                                                                                                                  int
	DefaultSize                                                                                                                                  string
	SizePools                                                                                                                                    map[string]string
	WorkerShapes                                                                                                                                 []WorkerShape
	SizePrices                                                                                                                                   map[string]cost.Rate
	SizeRates                                                                                                                                    map[string]int64
	SecondaryRegion                                                                                                                              string
	SecondarySizePools                                                                                                                           map[string]string
	PrimaryRegionLimit, SecondaryRegionLimit                                                                                                     int
	PrewarmBudgetMicros                                                                                                                          int64
	PrewarmMinutes                                                                                                                               int
	Containers                                                                                                                                   ContainerConfig
	InstallationID, RunnerGroupID                                                                                                                int64
}

func ConfigFromEnv() (Config, error) {
	c := Config{Mode: os.Getenv("MODE"), Project: os.Getenv("PROJECT_ID"), Region: os.Getenv("REGION"), Pool: os.Getenv("POOL_NAME"), Org: os.Getenv("GITHUB_ORG"), Repository: os.Getenv("GITHUB_REPOSITORY"), AppID: os.Getenv("GITHUB_APP_ID"), PrivateKeyFile: os.Getenv("GITHUB_PRIVATE_KEY_FILE"), WebhookSecretFile: os.Getenv("GITHUB_WEBHOOK_SECRET_FILE"), ControllerURL: strings.TrimRight(os.Getenv("CONTROLLER_URL"), "/"), Queue: os.Getenv("TASK_QUEUE"), TaskSA: os.Getenv("TASK_SERVICE_ACCOUNT"), WorkerSA: os.Getenv("WORKER_SERVICE_ACCOUNT"), APISA: os.Getenv("API_SERVICE_ACCOUNT"), MCPSA: os.Getenv("MCP_SERVICE_ACCOUNT")}
	c.RuntimeProvider = strings.TrimSpace(os.Getenv("SPOTCI_RUNTIME_PROVIDER"))
	c.WorkerProvider = strings.TrimSpace(os.Getenv("SPOTCI_WORKER_PROVIDER"))
	if c.WorkerProvider == "" {
		c.WorkerProvider = c.RuntimeProvider
	}
	c.OperatorPrincipal = strings.TrimSpace(os.Getenv("SPOTCI_AWS_OPERATOR_ROLE"))
	c.OperatorEmail = strings.ToLower(strings.TrimSpace(os.Getenv("SPOTCI_OPERATOR_EMAIL")))
	c.MaxCapacity = 2
	if raw := os.Getenv("SPOTCI_MAX_CAPACITY"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 20 {
			return c, errors.New("SPOTCI_MAX_CAPACITY must be 1–20")
		}
		c.MaxCapacity = n
	}
	c.DefaultSize = strings.TrimSpace(os.Getenv("SPOTCI_DEFAULT_SIZE"))
	if raw := os.Getenv("SPOTCI_SIZE_POOLS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.SizePools); err != nil {
			return c, errors.New("invalid SPOTCI_SIZE_POOLS JSON mapping")
		}
	}
	if raw := os.Getenv("SPOTCI_SIZE_RATES"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.SizeRates); err != nil {
			return c, errors.New("invalid SPOTCI_SIZE_RATES JSON mapping")
		}
	}
	if raw := os.Getenv("SPOTCI_WORKER_SHAPES"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.WorkerShapes); err != nil {
			return c, errors.New("invalid SPOTCI_WORKER_SHAPES JSON array")
		}
	}
	if raw := os.Getenv("SPOTCI_SIZE_PRICES"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.SizePrices); err != nil {
			return c, errors.New("invalid SPOTCI_SIZE_PRICES JSON mapping")
		}
	}
	if raw := os.Getenv("SPOTCI_PREWARM_BUDGET_MICROS"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return c, errors.New("invalid SPOTCI_PREWARM_BUDGET_MICROS")
		}
		c.PrewarmBudgetMicros = n
	}
	if c.PrewarmBudgetMicros > 0 {
		c.PrewarmMinutes = 5
	}
	if raw := os.Getenv("SPOTCI_PREWARM_MINUTES"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 30 {
			return c, errors.New("invalid SPOTCI_PREWARM_MINUTES")
		}
		c.PrewarmMinutes = n
	}
	c.SecondaryRegion = strings.TrimSpace(os.Getenv("SPOTCI_SECONDARY_REGION"))
	if raw := os.Getenv("SPOTCI_SECONDARY_SIZE_POOLS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.SecondarySizePools); err != nil {
			return c, errors.New("invalid SPOTCI_SECONDARY_SIZE_POOLS JSON mapping")
		}
	}
	for _, setting := range []struct {
		key   string
		value *int
	}{{"SPOTCI_PRIMARY_REGION_LIMIT", &c.PrimaryRegionLimit}, {"SPOTCI_SECONDARY_REGION_LIMIT", &c.SecondaryRegionLimit}} {
		if raw := os.Getenv(setting.key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n > c.MaxCapacity {
				return c, fmt.Errorf("invalid %s", setting.key)
			}
			*setting.value = n
		}
	}
	if err := validateRegionalConfig(c); err != nil {
		return c, err
	}
	if err := validateSizingConfig(c); err != nil {
		return c, err
	}
	c.InstallationID, _ = strconv.ParseInt(os.Getenv("GITHUB_INSTALLATION_ID"), 10, 64)
	c.RunnerGroupID, _ = strconv.ParseInt(os.Getenv("GITHUB_RUNNER_GROUP_ID"), 10, 64)
	var err error
	c.Containers, err = parseContainerConfig(os.Getenv("SPOTCI_CONTAINER_CONFIG"), c.Repository, c.RunnerGroupID)
	if err != nil {
		return c, err
	}
	if c.Mode != "controller" && c.Mode != "webhook" {
		return c, errors.New("MODE must be controller or webhook")
	}
	if c.Project == "" || c.Region == "" || c.Pool == "" || c.ControllerURL == "" || c.Queue == "" || c.TaskSA == "" || c.InstallationID <= 0 || c.Org == "" || !strings.HasPrefix(strings.ToLower(c.Repository), strings.ToLower(c.Org)+"/") {
		return c, errors.New("missing or invalid required installation settings")
	}
	if c.Containers.Enabled && (c.Containers.ServiceAccount == c.WorkerSA || c.Containers.ServiceAccount == c.TaskSA || c.Containers.ServiceAccount == c.APISA || c.Containers.ServiceAccount == c.MCPSA || c.Containers.ServiceAccount == "spotci-controller@"+c.Project+".iam.gserviceaccount.com" || c.Containers.ServiceAccount == "spotci-webhook@"+c.Project+".iam.gserviceaccount.com") {
		return c, errors.New("container hosts require a distinct service account")
	}
	if c.Containers.Enabled && c.Containers.ManagedPool != nil && c.Containers.ServiceAccount != "spotci-container-host@"+c.Project+".iam.gserviceaccount.com" {
		return c, errors.New("managed shared host requires its dedicated project service account")
	}
	if c.Mode == "controller" && (c.WorkerSA == "" || c.APISA == "" || c.AppID == "" || (c.PrivateKeyFile == "" && c.RuntimeDriver() != "aws") || c.RunnerGroupID <= 0) {
		return c, errors.New("missing controller settings")
	}
	if c.Mode == "webhook" && c.WebhookSecretFile == "" && c.RuntimeDriver() != "aws" {
		return c, errors.New("missing webhook secret file")
	}
	return c, nil
}

func (c Config) RuntimeDriver() string {
	if c.RuntimeProvider == "" {
		return "gcp"
	}
	return c.RuntimeProvider
}

func (c Config) WorkerDriver() string {
	if c.WorkerProvider == "" {
		return c.RuntimeDriver()
	}
	return c.WorkerProvider
}

func (c Config) workerProvider() string { return c.WorkerDriver() }
