package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecrpublic"
	"github.com/cenkalti/backoff/v7"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
)

const (
	ecrPublicRegistryPrefix = "public.ecr.aws"
	ecrPublicRegion         = "us-east-1"
)

var config Config

// ecrManager is an interface which defines the methods ECR private or public managers should implement.
type ecrManager interface {
	exists(name string) bool
	ensure(name string) error
	create(name string) error
	buildCache(nextToken *string) error
	buildCacheBackoff() backoff.Operation[struct{}]
}

// Config is the result of the parsed yaml file
type Config struct {
	Cleanup      bool         `yaml:"cleanup"` // deprecated: no effect, images are copied registry to registry
	Workers      int          `yaml:"workers"`
	CopyTimeout  *Duration    `yaml:"copy_timeout"` // optional deadline for copying a single tag, defaults to 30m
	Platforms    []string     `yaml:"platforms"`    // optional default platform filter for image indexes, empty means all
	Repositories []Repository `yaml:"repositories,flow"`
	Target       TargetConfig `yaml:"target"`
}

// TargetConfig contains info on where to mirror repositories to
type TargetConfig struct {
	Registry string `yaml:"registry"`
	Prefix   string `yaml:"prefix"`
}

// Repository is a single docker hub repository to mirror
type Repository struct {
	PrivateRegistry string            `yaml:"private_registry"`
	Name            string            `yaml:"name"`
	MatchTags       []string          `yaml:"match_tag"`
	DropTags        []string          `yaml:"ignore_tag"`
	MaxTags         int               `yaml:"max_tags"`
	MaxTagAge       *Duration         `yaml:"max_tag_age"`
	RemoteTagSource string            `yaml:"remote_tags_source"`
	RemoteTagConfig map[string]string `yaml:"remote_tags_config"`
	TargetPrefix    *string           `yaml:"target_prefix"`
	Host            string            `yaml:"host"`
	Platforms       []string          `yaml:"platforms"` // optional platform filter, overrides the top-level `platforms` when set; `[]` copies all platforms
}

// validatePlatforms checks the top-level and per-repository platform specs
func validatePlatforms(cfg Config) error {
	if _, err := parsePlatforms(cfg.Platforms); err != nil {
		return fmt.Errorf("top-level `platforms`: %w", err)
	}
	for _, repo := range cfg.Repositories {
		if _, err := parsePlatforms(repo.Platforms); err != nil {
			return fmt.Errorf("repository %s `platforms`: %w", repo.Name, err)
		}
	}
	return nil
}

func main() {
	// log level
	if rawLevel := os.Getenv("LOG_LEVEL"); rawLevel != "" {
		logLevel, err := log.ParseLevel(rawLevel)
		if err != nil {
			log.Fatal(err)
		}
		log.SetLevel(logLevel)
	}

	// mirror file to read
	configFile := "config.yaml"
	if f := os.Getenv("CONFIG_FILE"); f != "" {
		configFile = f
	}

	content, err := os.ReadFile(configFile)
	if err != nil {
		log.Fatal(fmt.Sprintf("Could not read config file: %s", err))
	}

	if err := yaml.Unmarshal(content, &config); err != nil {
		log.Fatal(fmt.Sprintf("Could not parse config file: %s", err))
	}

	if config.Target.Registry == "" {
		log.Fatal("Missing `target -> registry` yaml config")
	}

	if err := validatePlatforms(config); err != nil {
		log.Fatalf("Invalid platform config: %s", err)
	}

	if config.Cleanup {
		log.Warn("The `cleanup` config option is deprecated and has no effect: images are copied registry to registry and nothing is stored locally")
	}

	isPrivateECR := !strings.HasPrefix(config.Target.Registry, ecrPublicRegistryPrefix)

	if config.Workers == 0 {
		config.Workers = runtime.NumCPU()
	}

	// number of workers
	if w := os.Getenv("NUM_WORKERS"); w != "" {
		p, err := strconv.Atoi(w)
		if err != nil {
			log.Fatal(fmt.Sprintf("Could not parse NUM_WORKERS env: %s", err))
		}

		config.Workers = p
	}

	// init AWS client
	log.Info("Creating AWS client")
	cfg, err := awsconfig.LoadDefaultConfig(context.TODO())
	if err != nil {
		log.Fatalf("Unable to load AWS SDK config, %s", err)
	}

	// pre-load ECR repositories
	var ecrManager ecrManager

	if !isPrivateECR {
		// Override the AWS region with the ecrPublicRegion for ECR authentication.
		cfg.Region = ecrPublicRegion
		ecrManager = &ecrPublicManager{client: ecrpublic.NewFromConfig(cfg)}
	} else {
		ecrManager = &ecrPrivateManager{client: ecr.NewFromConfig(cfg)}
	}

	backoffSettings := backoff.NewExponentialBackOff()
	backoffSettings.InitialInterval = 1 * time.Second

	notifyError := func(err error, d time.Duration) {
		log.Errorf("%v (%s)", err, d.String())
	}

	if _, err = backoff.Retry(context.Background(), ecrManager.buildCacheBackoff(),
		backoff.WithBackOff(backoffSettings),
		backoff.WithMaxElapsedTime(10*time.Second),
		backoff.WithNotify(notifyError),
	); err != nil {
		log.Fatalf("Could not build ECR cache: %s", err)
	}

	workerCh := make(chan Repository, 5)
	var wg sync.WaitGroup

	// start background workers
	for i := 0; i < config.Workers; i++ {
		go worker(&wg, workerCh, ecrManager)
	}

	prefix := os.Getenv("PREFIX")

	// add jobs for the workers
	for _, repo := range config.Repositories {
		if prefix != "" && !strings.HasPrefix(repo.Name, prefix) {
			continue
		}

		wg.Add(1)
		workerCh <- repo
	}

	// wait for all workers to complete
	wg.Wait()
	log.Info("Done")
}

func worker(wg *sync.WaitGroup, workerCh chan Repository, ecrm ecrManager) {
	log.Debug("Starting worker")

	for {
		select {
		case repo := <-workerCh:
			// Check if the given host is from our support list.
			if repo.Host != "" && repo.Host != dockerHub && repo.Host != quay && repo.Host != gcr && repo.Host != k8s {
				log.Errorf("Could not pull images from host: %s. We support %s, %s, %s, and %s", repo.Host, dockerHub, quay, gcr, k8s)
				wg.Done()
				continue
			}

			// If Host is not specified, will mirror repos from Docker Hub.
			if repo.Host == "" {
				repo.Host = dockerHub
			}

			m := mirror{
				ecrManager: ecrm,
			}
			if err := m.setup(repo); err != nil {
				log.Errorf("Failed to setup mirror for repository %s: %s", repo.Name, err)
				wg.Done()
				continue
			}

			m.work()
			wg.Done()
		}
	}
}
