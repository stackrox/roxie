package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"dario.cat/mergo"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stackrox/roxie/internal/clusterdefaults"
	"github.com/stackrox/roxie/internal/component"
	"github.com/stackrox/roxie/internal/deployer"
	"github.com/stackrox/roxie/internal/env"
	"github.com/stackrox/roxie/internal/helpers"
	"github.com/stackrox/roxie/internal/imagetag"
	"github.com/stackrox/roxie/internal/k8s"
	log "github.com/stackrox/roxie/internal/logger"
	"github.com/stackrox/roxie/internal/manifest"
	"github.com/stackrox/roxie/internal/roxieenv"
	"github.com/stackrox/roxie/internal/stackroxversions"
	"github.com/stackrox/roxie/internal/types"
	"gopkg.in/yaml.v3"
)

var (
	sharedNamespace     = "stackrox"
	imagePreLoadCommand string
)

func newDeployCmd(settings *deployer.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deploy [component]",
		Short: "Deploy ACS components",
		Long: `Deploy ACS components (central, secured-cluster, operator).

Examples:
  roxie deploy central
  roxie deploy secured-cluster
  roxie deploy both
  roxie deploy operator`,
		ValidArgs: []string{"central", "secured-cluster", "both", "all", "operator"},
		Args:      cobra.MaximumNArgs(1),
		RunE:      runDeploy,
	}

	cmd.Flags().StringVar(&shell, "shell", "", "Shell to spawn after Central deployment")

	registerFlag(cmd, settings, "envrc", "Write environment to file instead of spawning sub-shell",
		withApplyFn("file", func(config *deployer.Config, filename string) error {
			config.Roxie.Envrc = new(filename)
			return nil
		}),
	)

	cmd.Flags().StringVar(&imagePreLoadCommand, "image-preload-command", "",
		`Use custom command for pre-loading images to local cluster. Image can be referenced as $IMAGE.
Pre-loading support for Kind and Minikube clusters is built-in. In case this is not sufficient
this flag can be used to tell roxie how to pre-load images for the current cluster.`)

	registerFlag(cmd, settings, "olm", "Deploy operator via OLM (requires OLM installed)",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			config.Operator.DeployViaOlm = new(val)
			return nil
		}),
	)

	registerFlag(cmd, settings, "konflux", "Use Konflux images",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			config.Roxie.KonfluxImages = new(val)
			return nil
		}),
	)

	registerFlag(cmd, settings, "deploy-operator", "Whether to deploy and manage the operator",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			config.Operator.SkipDeployment = new(!val)
			return nil
		}),
	)

	registerFlag(cmd, settings, "port-forwarding", "Enable localhost port-forward for Central",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			config.Central.PortForwarding = new(val)
			return nil
		}),
	)

	registerFlag(cmd, settings, "pause-reconciliation", "Pause reconciliation after deployment",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			config.Central.PauseReconciliation = new(val)
			config.SecuredCluster.PauseReconciliation = new(val)
			return nil
		}),
	)

	registerFlag(cmd, settings, "exposure", "Central exposure backend (loadbalancer, route, none)",
		withApplyFn("exposure", func(config *deployer.Config, val string) error {
			var exposure types.Exposure
			if err := yaml.Unmarshal([]byte(val), &exposure); err != nil {
				return err
			}
			config.Central.Exposure = new(exposure)
			return nil
		}),
	)

	registerFlag(cmd, settings, "resources", fmt.Sprintf("Resource sizing preset (%s)", types.ResourceProfilesJoined()),
		withApplyFn("resource-profile", func(config *deployer.Config, val string) error {
			var valParsed types.ResourceProfile
			if err := yaml.Unmarshal([]byte(val), &valParsed); err != nil {
				return err
			}
			config.Central.ResourceProfile = valParsed
			config.SecuredCluster.ResourceProfile = valParsed
			return nil
		}),
	)

	registerFlag(cmd, settings, "single-namespace", "Deploy all components in a single namespace ('stackrox')",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			// We do not support --single-namespace=false as of now.
			if val {
				config.Central.Namespace = sharedNamespace
				config.SecuredCluster.Namespace = sharedNamespace
			}
			return nil
		}),
	)

	registerFlag(cmd, settings, "tag", "Main image tag to use for deployment (takes precedence over MAIN_IMAGE_TAG environment variable)",
		withShortName("t"),
		withApplyFn("version", func(config *deployer.Config, mainImageTag string) error {
			config.Roxie.Version = imagetag.MainTag(mainImageTag)
			return nil
		}),
	)

	registerFlag(cmd, settings, "central-tag", "Image tag for Central (overrides --tag for Central)",
		withApplyFn("version", func(config *deployer.Config, tag string) error {
			config.Central.Operator.Version = imagetag.MainTag(tag)
			return nil
		}),
	)

	registerFlag(cmd, settings, "secured-cluster-tag", "Image tag for SecuredCluster (overrides --tag for SecuredCluster)",
		withApplyFn("version", func(config *deployer.Config, tag string) error {
			config.SecuredCluster.Operator.Version = imagetag.MainTag(tag)
			return nil
		}),
	)

	registerFlag(cmd, settings, "operator-env", "Operator environment variables (e.g., RELATED_IMAGE_MAIN=quay.io/...)",
		withApplyFn("env-var", func(config *deployer.Config, envExpr string) error {
			key, value, err := deployer.ParseOperatorEnvVar(envExpr)
			if err != nil {
				return fmt.Errorf("parsing operator env var: %w", err)
			}
			if config.Operator.EnvVars == nil {
				config.Operator.EnvVars = make(map[string]string)
			}
			config.Operator.EnvVars[key] = value
			return nil
		}),
	)

	registerFlag(cmd, settings, "features", "Feature flag settings (e.g., +ROX_FOO,-ROX_BAR,ROX_BAZ=true)",
		withApplyFn("feature-flags", func(config *deployer.Config, featureFlagExpr string) error {
			featureFlags, err := deployer.ParseFeatureFlags([]string{featureFlagExpr})
			if err != nil {
				return fmt.Errorf("parsing feature flags: %w", err)
			}
			for k, v := range featureFlags {
				config.Roxie.FeatureFlags[k] = v
			}
			return nil
		}),
	)

	registerFlag(cmd, settings, "central-wait", "maximum wait time for central to become ready (e.g., 5m, 10m)",
		withApplyFnDuration(func(config *deployer.Config, duration time.Duration) error {
			config.Central.DeployTimeout = duration
			return nil
		}),
	)

	registerFlag(cmd, settings, "secured-cluster-wait", "maximum wait time for secured cluster to become ready (e.g., 5m, 10m)",
		withApplyFnDuration(func(config *deployer.Config, duration time.Duration) error {
			config.SecuredCluster.DeployTimeout = duration
			return nil
		}),
	)

	registerFlag(cmd, settings, "early-readiness", "Only wait for essential workloads (central/sensor) to be ready",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			config.Central.EarlyReadiness = new(val)
			config.SecuredCluster.EarlyReadiness = new(val)
			return nil
		}),
	)

	registerFlag(cmd, settings, "eval", "Print environment as eval-able export statements to stdout",
		withNoOptDefVal("true"),
		withApplyFnBool(func(config *deployer.Config, val bool) error {
			if val {
				evalMode = true
				config.Roxie.Envrc = new("/dev/stdout")
			}
			return nil
		}),
	)

	cmd.MarkFlagsMutuallyExclusive("eval", "envrc")

	// Make --override an alias for --config, for backwards compatibility.
	cmd.Flags().SetNormalizeFunc(func(f *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "override" {
			name = "config"
		}
		return pflag.NormalizedName(name)
	})

	return cmd
}

// canSkipMainImageTagLookup reports whether no requested deployment behavior needs the main tag.
func canSkipMainImageTagLookup(
	components component.Component,
	config deployer.Config,
	customImagePreloaderConfigured bool,
) bool {
	// TODO(#377): Replace these hand-maintained conditions with lazy, cached main image tag resolution.
	if !config.Operator.SkipDeploymentEnabled() {
		return false
	}
	if components.IncludesCentral() && !config.Central.EarlyReadinessEnabled() && config.CentralVersion() == "" {
		return false
	}
	if components.IncludesSensor() && !config.SecuredCluster.EarlyReadinessEnabled() && config.SecuredClusterVersion() == "" {
		return false
	}
	hasLocalImagePreloader := customImagePreloaderConfigured ||
		config.Roxie.ClusterType == types.ClusterTypeKind ||
		config.Roxie.ClusterType == types.ClusterTypeMinikube
	if config.Roxie.ClusterType.IsLocal() && hasLocalImagePreloader && !config.Roxie.KonfluxImagesEnabled() &&
		(config.CentralVersion() == "" || config.SecuredClusterVersion() == "") {
		return false
	}
	return true
}

func ensureClusterType(config *deployer.Config, detect func() types.ClusterType) {
	if config.Roxie.ClusterType != "" {
		return
	}

	clusterType := detect()
	log.Dimf("Detected cluster type: %v", clusterType)
	config.Roxie.ClusterType = clusterType
}

func runDeploy(cmd *cobra.Command, args []string) error {
	if !dryRun {
		if err := env.Initialize(); err != nil {
			return err
		}
	}

	if env.RunningInteractively {
		log.Dim("Running with a controlling terminal.")
	} else {
		log.Dim("Running without a controlling terminal.")
	}

	components, err := component.FromArgs(args)
	if err != nil {
		return err
	}

	// Cluster-config retrieval happens before the full config (and thus the configured deploy
	// wait timeouts) is assembled, so give it its own short bounded context.
	setupCtx, setupCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer setupCancel()

	clusterConfig := retrieveClusterConfigForComponents(setupCtx, components)

	deploySettings, err := assembleConfigForCommand(clusterConfig, deploySettingsFromArgs, skipUserConfig)
	if err != nil {
		return err
	}
	ensureClusterType(&deploySettings, env.GetAutoDetectedClusterType)

	ctx, cancel := context.WithTimeout(context.Background(), computeDeployContextTimeout(components, deploySettings))
	defer cancel()

	if deploySettings.Roxie.Version != "" {
		log.Dimf("Using main image tag %s", deploySettings.Roxie.Version)
	} else if canSkipMainImageTagLookup(components, deploySettings, imagePreLoadCommand != "") {
		log.Dim("Skipping main image tag lookup because operator deployment is disabled")
	} else {
		mainImageTag, err := helpers.LookupMainImageTag(ctx, deploySettings.Roxie.ImageRegistry)
		if err != nil {
			return fmt.Errorf("looking up main image tag: %w", err)
		}
		deploySettings.Roxie.Version = imagetag.MainTag(mainImageTag)
	}

	if components.IncludesSensor() {
		if err := applySecuredClusterDefaults(&deploySettings.SecuredCluster); err != nil {
			return fmt.Errorf("applying SecuredCluster defaults: %w", err)
		}
	}

	if err := configureConfig(components, &deploySettings); err != nil {
		return err
	}

	if err := deployValidate(components, &deploySettings); err != nil {
		return err
	}

	d, err := deployer.New()
	if err != nil {
		return fmt.Errorf("failed to create deployer: %w", err)
	}
	defer d.Cleanup()

	d.SetConfig(deploySettings)

	if dryRun {
		log.Info("Exiting because of enabled dry run mode.")
		return nil
	}

	if env.RunningInRoxieContainer && d.NeedsPullSecrets(ctx) {
		if err := validateContainerizedCredentials(deploySettings.Roxie.ImageRegistry, deploySettings.Roxie.ClusterType); err != nil {
			return err
		}
	}

	// If we are deploying to a local cluster and the images exist locally, then we transfer them
	// to the local cluster.
	if deploySettings.Roxie.ClusterType.IsLocal() && !deploySettings.Roxie.KonfluxImagesEnabled() {
		var preLoader deployer.ImagePreLoader
		if imagePreLoadCommand != "" {
			preLoader = deployer.NewCustomImagePreloader(imagePreLoadCommand)
		} else {
			preLoader, err = d.GetPreLoaderForCluster()
			if err != nil {
				// ErrLocalImagesUnsupported indicates that roxie does not contain preloading
				// support for the respective cluster type. If preloading is required (because
				// the images do not exist on the remote registry), the user needs to take care
				// of the preloading.
				if errors.Is(err, deployer.ErrLocalImagesUnsupported) {
					log.Warningf("Image preloading not supported for cluster %s.", d.GetKubeContext())
					log.Warningf("Use --image-preload-command for specifying custom image preloading mechanism.")
				} else {
					return fmt.Errorf("obtaining image preloader for cluster: %w", err)
				}
			}
		}
		if preLoader != nil {
			log.Dimf("Using image pre-loader %q", preLoader.Name())
			if err := d.TryTransferLocalImages(ctx, preLoader); err != nil {
				// Best effort, keep running.
				log.Warningf("Transferring images to local cluster failed: %v", err)
			}
		}
	}

	if components.IncludesCentral() {
		d.PrintCentralDeploymentSummary()
	}
	if components.IncludesSensor() {
		d.PrintSecuredClusterDeploymentSummary()
	}

	if err := d.Deploy(ctx, components); err != nil {
		return fmt.Errorf("deployment failed: %w", err)
	}

	log.Success("🎉 Deployment complete!")

	// If Central was deployed, wait for it to be ready before entering subshell
	if components.IncludesCentral() {
		d.WaitForCentral(5 * time.Minute)
	}

	if !dryRun {
		roxieEnv := roxieenv.AssembleRoxieEnvironment(d.GetCentralDeploymentInfo())
		// The envrc shall not be persisted as part of the on-cluster manifest.
		// Hence we zero it out here prior to applying the manifest to the cluster.
		// This code can go once the on-cluster manifest has been reworked completely.
		manifestConfig := deploySettings
		manifestConfig.Roxie.Envrc = nil
		m := manifest.RoxieManifest{
			RoxieEnvironment: roxieEnv,
			Config:           manifestConfig,
		}
		if err := manifest.CreateManifestSecretOnCluster(ctx, m); err != nil {
			log.Warningf("Failed to save roxie manifest: %v", err)
		}

		if components.IncludesCentral() {
			if evalMode {
				tempDir, err := os.MkdirTemp("", "roxie-shell-*")
				if err != nil {
					return fmt.Errorf("failed to create temp dir: %w", err)
				}
				centralDeploymentInfo, err := manifest.ManifestToCentralDeploymentInfo(ctx, tempDir, &m)
				if err != nil {
					return fmt.Errorf("extracting central deployment info from manifest: %w", err)
				}

				printBanner(os.Stderr, centralDeploymentInfo)
				printExports(centralDeploymentInfo)
				return nil
			}

			if !deploySettings.Roxie.EnvrcSet() {
				if err := spawnSubshellForDeployerEnv(deploySettings.Roxie, d); err != nil {
					return fmt.Errorf("failed to spawn subshell: %w", err)
				}
			}
		}
	}

	return nil
}

// computeDeployContextTimeout returns how long the overall deploy context should live. It must
// outlive the per-component readiness waits, which run sequentially (Central, then SecuredCluster)
// and derive their own contexts from this one (see waitForComponentReady); since
// context.WithTimeout takes the earlier deadline, a fixed parent deadline would silently clamp the
// configured --central-wait / --secured-cluster-wait values. We therefore sum the DeployTimeouts of
// the components being deployed and add a margin for the surrounding setup/teardown steps that share
// the context. DeployTimeout is defaulted (20m per component) by assembleConfigForCommand for a
// fresh deploy; the fallback below keeps the context bounded if nothing contributes a positive value.
func computeDeployContextTimeout(components component.Component, cfg deployer.Config) time.Duration {
	const margin = 10 * time.Minute

	var budget time.Duration
	if components.IncludesCentral() {
		budget += cfg.Central.DeployTimeout
	}
	if components.IncludesSensor() {
		budget += cfg.SecuredCluster.DeployTimeout
	}
	if budget <= 0 {
		// No Central/SecuredCluster readiness wait contributes here (e.g. an operator-only deploy, or
		// a base config that left the timeouts unset); fall back to a sane default so the context is
		// still bounded.
		budget = deployer.DefaultCentralWaitTimeout
	}

	return budget + margin
}

func validateContainerizedCredentials(registry string, clusterType types.ClusterType) error {
	if os.Getenv("REGISTRY_USERNAME") == "" || os.Getenv("REGISTRY_PASSWORD") == "" {
		return fmt.Errorf("containerized mode requires REGISTRY_USERNAME and REGISTRY_PASSWORD environment variables for registry %s on clusters of type %s", registry, clusterType)
	}
	if _, err := os.Stat("/kubeconfig"); err != nil {
		return fmt.Errorf("containerized mode requires /kubeconfig file: %w", err)
	}
	return nil
}

func retrieveClusterConfigForComponents(
	ctx context.Context,
	components component.Component,
) *deployer.Config {
	clusterManifest, err := manifest.LoadManifestSecret(ctx)
	if err != nil {
		if errors.Is(err, k8s.ErrResourceNotFound) {
			log.Dim("No existing manifest found on cluster, starting from defaults")
		} else {
			log.Warningf("Failed to load manifest from cluster: %v", err)
		}
		return nil // Let's try to continue without manifest
	}

	if components == component.SecuredCluster && clusterManifest.Config.SecuredCluster.Spec != nil {
		// Reusing these fields from the config stored on the cluster would cause problems
		// during repeating sensor deploy & teardown cycles.
		delete(clusterManifest.Config.SecuredCluster.Spec, "clusterName")
		delete(clusterManifest.Config.SecuredCluster.Spec, "centralEndpoint")
	}

	return &clusterManifest.Config
}

func configureConfig(components component.Component, deploySettings *deployer.Config) error {
	clusterType := deploySettings.Roxie.ClusterType
	centralDeployLocally := components.IncludesCentral() && clusterType.IsLocal()
	sensorDeployLocally := components.IncludesSensor() && clusterType.IsLocal()

	defaults, err := clusterdefaults.ApplyClusterDefaults(deploySettings)
	if err != nil {
		return err
	}
	log.Debugf("Applying the following defaults based on cluster type %v:", clusterType)
	log.DebugMultilineYaml(defaults)

	// Deal with the "auto" resourceProfile.
	if deploySettings.Central.ResourceProfile == types.ResourceProfileAuto {
		profile := clusterdefaults.ResolveAutoResourceProfile(clusterType)
		log.Dimf("Selecting resource profile %v for Central", profile)
		deploySettings.Central.ResourceProfile = profile
	}
	if centralDeployLocally && deploySettings.Central.ResourceProfile == types.ResourceProfileAcsDefaults {
		log.Warning("You are deploying Central to a local cluster, it is recommended to specify a resource profile (or --resources=auto)")
	}

	if deploySettings.SecuredCluster.ResourceProfile == types.ResourceProfileAuto {
		profile := clusterdefaults.ResolveAutoResourceProfile(clusterType)
		log.Dimf("Selecting resource profile %v for SecuredCluster", profile)
		deploySettings.SecuredCluster.ResourceProfile = profile
	}
	if sensorDeployLocally && deploySettings.SecuredCluster.ResourceProfile == types.ResourceProfileAcsDefaults {
		log.Warning("You are deploying SecuredCluster to a local cluster, it is recommended to specify a resource profile (or --resources=auto)")
	}

	if components.IncludesCentral() {
		if err := deploySettings.Central.ConfigureSpec(&deploySettings.Roxie); err != nil {
			return fmt.Errorf("configuring Central spec: %w", err)
		}
	}
	if components.IncludesSensor() {
		if err := deploySettings.SecuredCluster.ConfigureSpec(&deploySettings.Roxie, &deploySettings.Central); err != nil {
			return fmt.Errorf("configuring SecuredCluster spec: %w", err)
		}
	}
	log.Debug("Deployment configuration:")
	log.DebugMultilineYaml(deploySettings)

	if !deploySettings.Central.PortForwardingSet() && !deploySettings.Central.ExposureEnabled() {
		log.Info("Enabling port-forwarding due to no exposure")
		deploySettings.Central.PortForwarding = new(true)
	}

	return nil
}

func deployValidate(components component.Component, deploySettings *deployer.Config) error {
	if components.IncludesCentral() && os.Getenv("ROXIE_SHELL") != "" {
		return errors.New("already in a roxie sub-shell (ROXIE_SHELL environment variable is set), please exit the shell and try again")
	}

	if components.IncludesCentral() && !env.RunningInteractively && !deploySettings.Roxie.EnvrcSet() {
		return errors.New("running without a controlling terminal requires --envrc or --eval to be set")
	}

	if deploySettings.Roxie.UsesCustomRegistry() {
		if err := validateImageRegistry(deploySettings.Roxie.ImageRegistry); err != nil {
			return err
		}
	}

	if env.RunningInRoxieContainer {
		// For running containerized we have specific requirements.
		if deploySettings.Central.PortForwardingEnabled() {
			return errors.New("containerized mode does not support port-forwarding")
		}
		if !deploySettings.Central.ExposureEnabled() {
			return errors.New("containerized mode requires Central exposure")
		}
	}

	if deploySettings.Operator.SkipDeploymentEnabled() && deploySettings.Operator.DeployViaOlmEnabled() {
		return errors.New("skipping operator deployment while also requesting deploying via OLM at the same time does not make sense")
	}

	if deploySettings.Operator.DeployViaOlmEnabled() && deploySettings.Roxie.UsesCustomRegistry() {
		return fmt.Errorf("deploying operator via OLM with a custom image registry (%s) is not supported", deploySettings.Roxie.ImageRegistry)
	}

	if deploySettings.Roxie.KonfluxImagesEnabled() {
		if deploySettings.Operator.DeployViaOlmEnabled() {
			return errors.New("using Konflux images while deploying operator via OLM is not supported")
		}
		if deploySettings.Roxie.UsesCustomRegistry() {
			return fmt.Errorf("using Konflux images with a custom image registry (%s) is not supported", deploySettings.Roxie.ImageRegistry)
		}
	}

	if deploySettings.HasMixedVersions() {
		log.Dimf("Mixed versions detected (configured via --central-tag / --secured-cluster-tag or central.version / securedCluster.version)")
		if deploySettings.Operator.DeployViaOlmEnabled() {
			return errors.New("mixed versions are not supported with OLM deployment mode")
		}
	}

	if components.IncludesCentral() && !deploySettings.Central.EarlyReadinessEnabled() {
		if err := checkEarlyReadinessSupport("Central", deploySettings.CentralVersion()); err != nil {
			return err
		}
	}
	if components.IncludesSensor() && !deploySettings.SecuredCluster.EarlyReadinessEnabled() {
		if err := checkEarlyReadinessSupport("SecuredCluster", deploySettings.SecuredClusterVersion()); err != nil {
			return err
		}
	}

	return nil
}

// validateImageRegistry checks that registry is a well-formed "host/org" string, e.g. "quay.io/rhacs-eng".
func validateImageRegistry(registry string) error {
	host, orgPath, hasPath := strings.Cut(registry, "/")
	if !hasPath || orgPath == "" {
		return fmt.Errorf("roxie.imageRegistry must include a registry host and org path (e.g. quay.io/rhacs-eng), got: %s", registry)
	}
	if _, err := name.NewRegistry(host); err != nil {
		return fmt.Errorf("roxie.imageRegistry has an invalid registry host %q: %w", host, err)
	}
	if _, err := name.NewRepository(registry); err != nil {
		return fmt.Errorf("roxie.imageRegistry has an invalid org path: %w", err)
	}
	return nil
}

func checkEarlyReadinessSupport(componentName string, tag imagetag.MainTag) error {
	// The main image tag is not reliably parseable as semver, so we derive the operator
	// tag (via ToOperator) for the constraint check.
	version := tag.ToOperatorTag().String()
	hasSupport, err := stackroxversions.SupportsAdditionalPrinterColumns(version)
	if err != nil {
		return fmt.Errorf("checking version constraint on %s operator version %s: %w", componentName, version, err)
	}
	if !hasSupport {
		return fmt.Errorf("--early-readiness=false can only be used for StackRox versions satisfying %s (%s version %s does not)",
			stackroxversions.SupportsAdditionalPrinterColumnsConstraint.String(), componentName, version)
	}
	return nil
}

func applySecuredClusterDefaults(config *deployer.SecuredClusterConfig) error {
	if config.Spec == nil {
		config.Spec = make(map[string]any)
	}
	if err := mergo.Merge(&config.Spec, &map[string]any{
		"clusterName": generateClusterName(),
		"imagePullSecrets": []any{
			map[string]any{
				"name": "stackrox",
			},
		},
	}, mergo.WithAppendSlice); err != nil {
		return err
	}
	return deduplicateImagePullSecrets(config.Spec)
}

// deduplicateImagePullSecrets keeps the first entry for each named secret.
func deduplicateImagePullSecrets(spec map[string]any) error {
	var pullSecrets []any
	if value, found := spec["imagePullSecrets"]; found {
		var ok bool
		pullSecrets, ok = value.([]any)
		if !ok {
			return fmt.Errorf("expected imagePullSecrets to be a list, got %T", value)
		}
	}

	deduplicated := make([]any, 0, len(pullSecrets))
	seenNames := make(map[string]struct{}, len(pullSecrets))
	for _, pullSecret := range pullSecrets {
		secret, ok := pullSecret.(map[string]any)
		if ok {
			if name, ok := secret["name"].(string); ok && name != "" {
				if _, found := seenNames[name]; found {
					continue
				}
				seenNames[name] = struct{}{}
			}
		}
		deduplicated = append(deduplicated, pullSecret)
	}
	spec["imagePullSecrets"] = deduplicated
	return nil
}

func generateClusterName() string {
	var randInt int64
	bigInt, err := rand.Int(rand.Reader, big.NewInt(9000))
	if err == nil {
		// Don't want to do error handling here.
		randInt = bigInt.Int64() + 1000
	}

	return fmt.Sprintf("sensor-%d", randInt)
}
