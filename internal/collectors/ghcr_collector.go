package collectors

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ghcr-exporter/internal/config"
	"ghcr-exporter/internal/metrics"
	"github.com/d0ugal/promexporter/app"
	"github.com/d0ugal/promexporter/tracing"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
)

// githubAPIBaseURL is the GitHub REST API root. Tests point a collector at a fake server instead.
const githubAPIBaseURL = "https://api.github.com"

// A package collection is retried packageRetries times, waiting packageRetryDelay,
// then twice as long each time, so a transient API error does not fail it.
const (
	packageRetries    = 3
	packageRetryDelay = 2 * time.Second
)

type GHCRCollector struct {
	config     *config.Config
	metrics    *metrics.GHCRRegistry
	app        *app.App
	client     *http.Client
	token      string
	apiBaseURL string
	retryDelay time.Duration

	mu         sync.Mutex
	discovered map[string][]string // package names last found for each owner
}

// GHCRPackageResponse represents the response from GHCR API
type GHCRPackageResponse struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	PackageType string `json:"package_type"`
	Owner       struct {
		Login string `json:"login"`
	} `json:"owner"`
	Repository struct {
		ID       int    `json:"id"`
		NodeID   string `json:"node_id"`
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
	} `json:"repository"`
	VersionCount int    `json:"version_count"`
	Visibility   string `json:"visibility"`
	URL          string `json:"url"`
	// HTMLURL is the package page, where the download count is scraped from.
	HTMLURL string `json:"html_url"`
}

// GHCRVersionResponse represents the response for package versions
type GHCRVersionResponse struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	PackageHTML string `json:"package_html"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	HTMLURL     string `json:"html_url"`
	Metadata    struct {
		PackageType string `json:"package_type"`
		Container   struct {
			Tags []string `json:"tags"`
		} `json:"container"`
	} `json:"metadata"`
	PackageFiles []struct {
		DownloadURL string `json:"download_url"`
		ID          int    `json:"id"`
		Name        string `json:"name"`
		Size        int    `json:"size"`
		ContentType string `json:"content_type"`
		State       string `json:"state"`
	} `json:"package_files"`
}

func NewGHCRCollector(cfg *config.Config, registry *metrics.GHCRRegistry, app *app.App) *GHCRCollector {
	return &GHCRCollector{
		config:  cfg,
		metrics: registry,
		app:     app,
		client: &http.Client{
			Timeout:   30 * time.Second,
			Transport: otelhttp.NewTransport(http.DefaultTransport),
		},
		token:      cfg.GitHub.Token.Value(),
		apiBaseURL: githubAPIBaseURL,
		retryDelay: packageRetryDelay,
	}
}

func (gc *GHCRCollector) Start(ctx context.Context) {
	go gc.run(ctx)
}

func (gc *GHCRCollector) run(ctx context.Context) {
	// Create individual tickers for each package
	tickers := make(map[string]*time.Ticker)

	defer func() {
		for _, ticker := range tickers {
			ticker.Stop()
		}
	}()

	// Start individual tickers for each package
	for _, group := range gc.config.Packages {
		interval := gc.config.GetPackageInterval(group)
		ticker := time.NewTicker(time.Duration(interval) * time.Second)
		tickers[group.GetName()] = ticker

		// Initial collection for this package
		gc.collectSinglePackage(ctx, group.GetName(), group)

		// Start goroutine for this package
		go func(pkg config.PackageGroup) {
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					gc.collectSinglePackage(ctx, pkg.GetName(), pkg)
				}
			}
		}(group)
	}

	// Wait for context cancellation
	<-ctx.Done()
	slog.Info("GHCR collector stopped")
}

func (gc *GHCRCollector) collectSinglePackage(ctx context.Context, name string, pkg config.PackageGroup) {
	startTime := time.Now()
	interval := gc.config.GetPackageInterval(pkg)

	// Create span for collection cycle
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "ghcr-collector", "collect-package")

		collectorSpan.SetAttributes(
			attribute.String("package.name", name),
			attribute.String("package.owner", pkg.Owner),
			attribute.String("package.repo", pkg.Repo),
			attribute.Int("package.interval", interval),
		)

		spanCtx = collectorSpan.Context() //nolint:contextcheck // Standard OpenTelemetry pattern: extract context from span
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	// If repo is not specified, discover all repos for the owner
	if pkg.Repo == "" {
		gc.collectOwnerPackages(spanCtx, name, pkg)
		return
	}

	slog.Debug("Starting GHCR package metrics collection", "name", name, "owner", pkg.Owner, "repo", pkg.Repo)

	if collectorSpan != nil {
		collectorSpan.AddEvent("collection_started",
			attribute.String("package.name", name),
			attribute.String("package.owner", pkg.Owner),
			attribute.String("package.repo", pkg.Repo),
		)
	}

	// Retry with exponential backoff
	retryStart := time.Now()
	err := gc.retryWithBackoff(spanCtx, func() error {
		return gc.collectPackageMetrics(spanCtx, pkg.Repo, pkg)
	}, packageRetries, gc.retryDelay)
	retryDuration := time.Since(retryStart).Seconds()

	if err != nil {
		slog.Error("Failed to collect package metrics after retries", "name", name, "error", err)

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("retry.duration_seconds", retryDuration),
				attribute.Int("retry.attempts", 3),
			)
			collectorSpan.RecordError(err, attribute.String("package.name", name))
			collectorSpan.AddEvent("collection_failed",
				attribute.String("package.name", name),
				attribute.String("error", err.Error()),
			)
		}

		gc.metrics.CollectionFailedCounter.With(prometheus.Labels{
			"repo":     name,
			"interval": strconv.Itoa(interval),
		}).Inc()

		return
	}

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("retry.duration_seconds", retryDuration),
		)
		collectorSpan.AddEvent("collection_success",
			attribute.String("package.name", name),
		)
	}

	gc.metrics.CollectionSuccessCounter.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Inc()
	// Expose configured interval as a numeric gauge for PromQL arithmetic
	gc.metrics.CollectionIntervalGauge.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Set(float64(interval))

	duration := time.Since(startTime).Seconds()
	gc.metrics.CollectionDurationGauge.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Set(duration)
	gc.metrics.CollectionTimestampGauge.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Set(float64(time.Now().Unix()))

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("collection.duration_seconds", duration),
		)
		collectorSpan.AddEvent("collection_completed",
			attribute.String("package.name", name),
			attribute.Float64("duration_seconds", duration),
		)
	}

	slog.Debug("GHCR package metrics collection completed", "name", name, "duration", duration)
}

// collectOwnerPackages discovers and collects metrics for all packages owned by the specified owner
func (gc *GHCRCollector) collectOwnerPackages(ctx context.Context, name string, pkg config.PackageGroup) {
	startTime := time.Now()
	interval := gc.config.GetPackageInterval(pkg)

	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "ghcr-collector", "collect-owner-packages")
		collectorSpan.SetAttributes(
			attribute.String("package.name", name),
			attribute.String("package.owner", pkg.Owner),
		)

		spanCtx = collectorSpan.Context() //nolint:contextcheck // Standard OpenTelemetry pattern: extract context from span
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	slog.Debug("Starting GHCR owner package discovery", "name", name, "owner", pkg.Owner)

	// Get all packages for the owner
	discoveryStart := time.Now()
	packages, err := gc.getOwnerPackages(spanCtx, pkg.Owner)
	discoveryDuration := time.Since(discoveryStart).Seconds()

	if err != nil {
		slog.Error("Failed to get owner packages", "name", name, "owner", pkg.Owner, "error", err)

		if collectorSpan != nil {
			collectorSpan.RecordError(err, attribute.String("package.owner", pkg.Owner))
			collectorSpan.AddEvent("discovery_failed",
				attribute.String("package.owner", pkg.Owner),
				attribute.String("error", err.Error()),
			)
		}

		gc.metrics.CollectionFailedCounter.With(prometheus.Labels{
			"repo":     name,
			"interval": strconv.Itoa(interval),
		}).Inc()

		return
	}

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Int("discovery.package_count", len(packages)),
			attribute.Float64("discovery.duration_seconds", discoveryDuration),
		)
		collectorSpan.AddEvent("discovery_completed",
			attribute.Int("package_count", len(packages)),
			attribute.Float64("duration_seconds", discoveryDuration),
		)
	}

	slog.Debug("Discovered packages for owner", "name", name, "owner", pkg.Owner, "package_count", len(packages))

	gc.dropMissingPackages(pkg.Owner, packages)

	// Collect metrics for each discovered package
	successCount := 0

	for _, discoveredPkg := range packages {
		// Create a PackageGroup for the discovered package
		discoveredGroup := config.PackageGroup{
			Owner: pkg.Owner,
			Repo:  discoveredPkg.Name,
		}

		err := gc.retryWithBackoff(spanCtx, func() error {
			return gc.collectPackageMetrics(spanCtx, discoveredPkg.Name, discoveredGroup)
		}, packageRetries, gc.retryDelay)
		if err != nil {
			slog.Warn("Failed to collect metrics for discovered package",
				"name", name,
				"owner", pkg.Owner,
				"package", discoveredPkg.Name,
				"error", err)
		} else {
			successCount++
		}
	}

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Int("collection.successful", successCount),
			attribute.Int("collection.total", len(packages)),
		)
		collectorSpan.AddEvent("collection_completed",
			attribute.Int("successful", successCount),
			attribute.Int("total", len(packages)),
		)
	}

	// One failed package makes the whole collection a failure, as for a single
	// package: counted as a success, a package that never collects goes unnoticed.
	if failedCount := len(packages) - successCount; failedCount > 0 {
		slog.Error("Failed to collect some discovered packages",
			"name", name,
			"owner", pkg.Owner,
			"failed", failedCount,
			"total", len(packages))

		gc.metrics.CollectionFailedCounter.With(prometheus.Labels{
			"repo":     name,
			"interval": strconv.Itoa(interval),
		}).Inc()

		return
	}

	gc.metrics.CollectionSuccessCounter.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Inc()
	gc.metrics.CollectionIntervalGauge.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Set(float64(interval))

	duration := time.Since(startTime).Seconds()
	gc.metrics.CollectionDurationGauge.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Set(duration)
	gc.metrics.CollectionTimestampGauge.With(prometheus.Labels{
		"repo":     name,
		"interval": strconv.Itoa(interval),
	}).Set(float64(time.Now().Unix()))

	slog.Info("GHCR owner package discovery completed",
		"name", name,
		"owner", pkg.Owner,
		"total_packages", len(packages),
		"successful_collections", successCount,
		"duration", duration)
}

// dropMissingPackages removes the series of packages that were found for an
// owner last time and have since been deleted or renamed.
func (gc *GHCRCollector) dropMissingPackages(owner string, packages []GHCRPackageResponse) {
	names := make([]string, 0, len(packages))
	for _, pkg := range packages {
		names = append(names, pkg.Name)
	}

	gc.mu.Lock()
	defer gc.mu.Unlock()

	for _, name := range gc.discovered[owner] {
		if slices.Contains(names, name) {
			continue
		}

		slog.Info("Package no longer exists", "owner", owner, "package", name)

		labels := prometheus.Labels{"owner": owner, "repo": name}
		gc.metrics.PackageDownloadsGauge.Delete(labels)
		gc.metrics.PackageDownloadStatsGauge.Delete(labels)
		gc.metrics.PackageLastPublishedGauge.Delete(labels)
	}

	if gc.discovered == nil {
		gc.discovered = map[string][]string{}
	}

	gc.discovered[owner] = names
}

func (gc *GHCRCollector) collectPackageMetrics(ctx context.Context, repo string, pkg config.PackageGroup) error {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "ghcr-collector", "collect-package-metrics")
		collectorSpan.SetAttributes(
			attribute.String("package.owner", pkg.Owner),
			attribute.String("package.repo", pkg.Repo),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	slog.Debug("Collecting metrics for package",
		"owner", pkg.Owner,
		"repo", pkg.Repo,
		"package", pkg.Repo)

	// Check if we have a GitHub token
	if gc.token == "" {
		err := fmt.Errorf("GitHub token required to access package information")
		if collectorSpan != nil {
			collectorSpan.RecordError(err)
		}

		return err
	}

	// Get package information from GitHub API
	packageInfoStart := time.Now()
	packageInfo, err := gc.getPackageInfo(spanCtx, pkg.Owner, pkg.Repo, pkg.Repo)
	packageInfoDuration := time.Since(packageInfoStart).Seconds()

	if err != nil {
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("package_info.duration_seconds", packageInfoDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "get-package-info"))
		}

		return fmt.Errorf("failed to get package info: %w", err)
	}

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("package_info.duration_seconds", packageInfoDuration),
			attribute.Int("package_info.version_count", packageInfo.VersionCount),
		)
		collectorSpan.AddEvent("package_info_retrieved",
			attribute.Int("version_count", packageInfo.VersionCount),
		)
	}

	// Get package versions for more detailed metrics
	versionsStart := time.Now()
	versions, err := gc.getPackageVersions(spanCtx, pkg.Owner, pkg.Repo, pkg.Repo)
	versionsDuration := time.Since(versionsStart).Seconds()

	if err != nil {
		slog.Warn("Failed to get package versions", "error", err)

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("package_versions.duration_seconds", versionsDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "get-package-versions"))
			collectorSpan.AddEvent("package_versions_failed",
				attribute.String("error", err.Error()),
			)
		}
		// Continue with basic metrics even if versions fail
		versions = []GHCRVersionResponse{}
	} else {
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("package_versions.duration_seconds", versionsDuration),
				attribute.Int("package_versions.count", len(versions)),
			)
			collectorSpan.AddEvent("package_versions_retrieved",
				attribute.Int("count", len(versions)),
			)
		}
	}

	// Update metrics
	updateStart := time.Now()

	gc.updatePackageMetrics(spanCtx, pkg, packageInfo, versions)

	updateDuration := time.Since(updateStart).Seconds()

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("update_metrics.duration_seconds", updateDuration),
		)
		collectorSpan.AddEvent("metrics_updated",
			attribute.Float64("duration_seconds", updateDuration),
		)
	}

	return nil
}

func (gc *GHCRCollector) getPackageInfo(ctx context.Context, owner, repo, packageName string) (*GHCRPackageResponse, error) {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "ghcr-collector", "get-package-info")
		collectorSpan.SetAttributes(
			attribute.String("package.owner", owner),
			attribute.String("package.name", packageName),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	apiStart := time.Now()
	resp, err := gc.makeGitHubAPIRequest(spanCtx, packagePath(owner, packageName))
	apiDuration := time.Since(apiStart).Seconds()

	if err != nil {
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("api_request.duration_seconds", apiDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "api-request"))
		}

		return nil, err
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("Error closing response body", "error", err)
		}
	}()

	decodeStart := time.Now()

	var packageInfo GHCRPackageResponse
	if err := json.NewDecoder(resp.Body).Decode(&packageInfo); err != nil {
		if collectorSpan != nil {
			collectorSpan.RecordError(err, attribute.String("operation", "json-decode"))
		}

		return nil, err
	}

	decodeDuration := time.Since(decodeStart).Seconds()

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("api_request.duration_seconds", apiDuration),
			attribute.Float64("json_decode.duration_seconds", decodeDuration),
			attribute.Int("package.version_count", packageInfo.VersionCount),
		)
		collectorSpan.AddEvent("package_info_decoded",
			attribute.Int("version_count", packageInfo.VersionCount),
		)
	}

	return &packageInfo, nil
}

// packagePath returns the API path of a container package. Names can be nested
// ("charts/app"): the API takes the name as one path segment, so the slash is
// escaped ("charts%2Fapp"), or GitHub answers 404.
func packagePath(owner, packageName string) string {
	return fmt.Sprintf("/users/%s/packages/container/%s", owner, url.PathEscape(packageName))
}

// makeGitHubAPIRequest makes a request to GitHub API, trying user endpoint first, then org endpoint
func (gc *GHCRCollector) makeGitHubAPIRequest(ctx context.Context, path string) (*http.Response, error) {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "ghcr-collector", "make-github-api-request")
		collectorSpan.SetAttributes(
			attribute.String("api.path", path),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	// Try user endpoint first
	userURL := gc.apiBaseURL + path
	slog.Debug("Making GitHub API request", "url", userURL, "path", path)

	if collectorSpan != nil {
		collectorSpan.AddEvent("user_endpoint_attempt",
			attribute.String("url", userURL),
		)
	}

	userReqStart := time.Now()

	userReq, err := http.NewRequestWithContext(spanCtx, http.MethodGet, userURL, nil)
	if err != nil {
		if collectorSpan != nil {
			collectorSpan.RecordError(err, attribute.String("operation", "create-request"))
		}

		return nil, err
	}

	userReq.Header.Set("Accept", "application/vnd.github.v3+json")

	if gc.token != "" {
		userReq.Header.Set("Authorization", "Bearer "+gc.token)
	}

	userResp, err := gc.client.Do(userReq)
	userReqDuration := time.Since(userReqStart).Seconds()

	if err != nil {
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("user_endpoint.duration_seconds", userReqDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "user-endpoint-request"))
		}

		return nil, err
	}

	slog.Debug("GitHub API response", "url", userURL, "status_code", userResp.StatusCode)

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Int("user_endpoint.status_code", userResp.StatusCode),
			attribute.Float64("user_endpoint.duration_seconds", userReqDuration),
		)
	}

	// If user endpoint succeeds, return the response
	if userResp.StatusCode == http.StatusOK {
		if collectorSpan != nil {
			collectorSpan.AddEvent("user_endpoint_success",
				attribute.Int("status_code", userResp.StatusCode),
			)
		}

		return userResp, nil
	}

	// If user endpoint returns 404, try org endpoint
	if userResp.StatusCode == http.StatusNotFound {
		if err := userResp.Body.Close(); err != nil {
			slog.Error("Error closing user response body", "error", err)
		}

		if collectorSpan != nil {
			collectorSpan.AddEvent("org_endpoint_attempt",
				attribute.Int("user_endpoint_status", userResp.StatusCode),
			)
		}

		// Replace /users/ with /orgs/ in the path
		orgPath := strings.Replace(path, "/users/", "/orgs/", 1)
		orgURL := gc.apiBaseURL + orgPath
		slog.Debug("Trying org endpoint", "url", orgURL, "path", orgPath)

		orgReqStart := time.Now()

		orgReq, err := http.NewRequestWithContext(spanCtx, http.MethodGet, orgURL, nil)
		if err != nil {
			if collectorSpan != nil {
				collectorSpan.RecordError(err, attribute.String("operation", "create-org-request"))
			}

			return nil, err
		}

		orgReq.Header.Set("Accept", "application/vnd.github.v3+json")

		if gc.token != "" {
			orgReq.Header.Set("Authorization", "Bearer "+gc.token)
		}

		orgResp, err := gc.client.Do(orgReq)
		orgReqDuration := time.Since(orgReqStart).Seconds()

		if err != nil {
			if collectorSpan != nil {
				collectorSpan.SetAttributes(
					attribute.Float64("org_endpoint.duration_seconds", orgReqDuration),
				)
				collectorSpan.RecordError(err, attribute.String("operation", "org-endpoint-request"))
			}

			return nil, err
		}

		slog.Debug("GitHub org API response", "url", orgURL, "status_code", orgResp.StatusCode)

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Int("org_endpoint.status_code", orgResp.StatusCode),
				attribute.Float64("org_endpoint.duration_seconds", orgReqDuration),
			)
		}

		if orgResp.StatusCode == http.StatusOK {
			if collectorSpan != nil {
				collectorSpan.AddEvent("org_endpoint_success",
					attribute.Int("status_code", orgResp.StatusCode),
				)
			}

			return orgResp, nil
		}

		// If both fail, return the org endpoint error
		if err := orgResp.Body.Close(); err != nil {
			slog.Error("Error closing org response body", "error", err)
		}

		err = &APIStatusError{StatusCode: orgResp.StatusCode}
		if collectorSpan != nil {
			collectorSpan.RecordError(err, attribute.Int("status_code", orgResp.StatusCode))
		}

		return nil, err
	}

	// If user endpoint fails with something other than 404, return that error
	if err := userResp.Body.Close(); err != nil {
		slog.Error("Error closing user response body", "error", err)
	}

	err = &APIStatusError{StatusCode: userResp.StatusCode}
	if collectorSpan != nil {
		collectorSpan.RecordError(err, attribute.Int("status_code", userResp.StatusCode))
	}

	return nil, err
}

func (gc *GHCRCollector) getPackageVersions(ctx context.Context, owner, repo, packageName string) ([]GHCRVersionResponse, error) {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "ghcr-collector", "get-package-versions")
		collectorSpan.SetAttributes(
			attribute.String("package.owner", owner),
			attribute.String("package.name", packageName),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	apiStart := time.Now()
	resp, err := gc.makeGitHubAPIRequest(spanCtx, packagePath(owner, packageName)+"/versions")
	apiDuration := time.Since(apiStart).Seconds()

	if err != nil {
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("api_request.duration_seconds", apiDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "api-request"))
		}

		return nil, err
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("Error closing response body", "error", err)
		}
	}()

	decodeStart := time.Now()

	var versions []GHCRVersionResponse
	if err := json.NewDecoder(resp.Body).Decode(&versions); err != nil {
		if collectorSpan != nil {
			collectorSpan.RecordError(err, attribute.String("operation", "json-decode"))
		}

		return nil, err
	}

	decodeDuration := time.Since(decodeStart).Seconds()

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("api_request.duration_seconds", apiDuration),
			attribute.Float64("json_decode.duration_seconds", decodeDuration),
			attribute.Int("package_versions.count", len(versions)),
		)
		collectorSpan.AddEvent("package_versions_decoded",
			attribute.Int("count", len(versions)),
		)
	}

	return versions, nil
}

func (gc *GHCRCollector) updatePackageMetrics(ctx context.Context, pkg config.PackageGroup, packageInfo *GHCRPackageResponse, versions []GHCRVersionResponse) {
	tracer := gc.app.GetTracer()

	var (
		collectorSpan *tracing.CollectorSpan
		spanCtx       context.Context //nolint:contextcheck // Extracting context from span for child operations
	)

	if tracer != nil && tracer.IsEnabled() {
		collectorSpan = tracer.NewCollectorSpan(ctx, "ghcr-collector", "update-package-metrics")
		collectorSpan.SetAttributes(
			attribute.String("package.owner", pkg.Owner),
			attribute.String("package.repo", pkg.Repo),
			attribute.Int("versions.count", len(versions)),
		)

		spanCtx = collectorSpan.Context()
		defer collectorSpan.End()
	} else {
		spanCtx = ctx
	}

	// Update package-level metrics with real data
	// Note: GitHub API doesn't provide download statistics for packages
	// We'll use version count as a proxy metric and track last published time
	lastPublishedStart := time.Now()

	var lastPublished time.Time

	// Find the most recent version
	for _, version := range versions {
		// Parse the created_at timestamp
		if created, err := time.Parse(time.RFC3339, version.CreatedAt); err == nil {
			if created.After(lastPublished) {
				lastPublished = created
			}
		}
	}

	lastPublishedDuration := time.Since(lastPublishedStart).Seconds()

	// Update package-level metrics
	// Use version count as a proxy for activity (more versions = more activity)
	gc.metrics.PackageDownloadsGauge.With(prometheus.Labels{
		"owner": pkg.Owner,
		"repo":  pkg.Repo,
	}).Set(float64(packageInfo.VersionCount))

	// Try to get actual download statistics from the package page
	downloadStatsStart := time.Now()
	downloadCount, err := gc.getPackageDownloadStats(spanCtx, pkg.Owner, pkg.Repo, packageInfo.HTMLURL)
	downloadStatsDuration := time.Since(downloadStatsStart).Seconds()

	if err != nil {
		slog.Warn("Failed to get download statistics", "package", pkg.Repo, "error", err)

		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("download_stats.duration_seconds", downloadStatsDuration),
			)
			collectorSpan.RecordError(err, attribute.String("operation", "get-download-stats"))
		}
		// Set to -1 to indicate no data available
		gc.metrics.PackageDownloadStatsGauge.With(prometheus.Labels{
			"owner": pkg.Owner,
			"repo":  pkg.Repo,
		}).Set(-1)
	} else {
		if collectorSpan != nil {
			collectorSpan.SetAttributes(
				attribute.Float64("download_stats.duration_seconds", downloadStatsDuration),
				attribute.Int64("download_stats.count", downloadCount),
			)
			collectorSpan.AddEvent("download_stats_retrieved",
				attribute.Int64("count", downloadCount),
			)
		}

		gc.metrics.PackageDownloadStatsGauge.With(prometheus.Labels{
			"owner": pkg.Owner,
			"repo":  pkg.Repo,
		}).Set(float64(downloadCount))
	}

	if !lastPublished.IsZero() {
		gc.metrics.PackageLastPublishedGauge.With(prometheus.Labels{
			"owner": pkg.Owner,
			"repo":  pkg.Repo,
		}).Set(float64(lastPublished.Unix()))
	}

	if collectorSpan != nil {
		collectorSpan.SetAttributes(
			attribute.Float64("last_published.duration_seconds", lastPublishedDuration),
			attribute.Int("metrics.version_count", packageInfo.VersionCount),
			attribute.Int64("metrics.download_count", downloadCount),
		)
		collectorSpan.AddEvent("metrics_updated",
			attribute.Int("version_count", packageInfo.VersionCount),
			attribute.Int64("download_count", downloadCount),
		)
	}

	slog.Debug("Updated package metrics",
		"package", pkg.Repo,
		"version_count", packageInfo.VersionCount,
		"download_count", downloadCount,
		"last_published", lastPublished.Format(time.RFC3339))
}

// APIStatusError is a GitHub API response that was not a success.
type APIStatusError struct {
	StatusCode int
}

func (e *APIStatusError) Error() string {
	return fmt.Sprintf("API request failed with status %d", e.StatusCode)
}

// retryable reports whether err may go away on its own. A 4xx answer (a
// missing package, a bad token) repeats on every attempt, except a timeout
// or a rate limit; transport errors and 5xx answers are worth another try.
func retryable(err error) bool {
	var statusErr *APIStatusError
	if !errors.As(err, &statusErr) {
		return true
	}

	switch statusErr.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}

	return statusErr.StatusCode < 400 || statusErr.StatusCode >= 500
}

func (gc *GHCRCollector) retryWithBackoff(ctx context.Context, operation func() error, maxRetries int, initialDelay time.Duration) error {
	var lastErr error

	delay := initialDelay

	for i := 0; i <= maxRetries; i++ {
		err := operation()
		if err == nil {
			return nil
		}

		lastErr = err

		if !retryable(err) {
			return fmt.Errorf("operation failed, not retrying: %w", err)
		}

		if i == maxRetries {
			break
		}

		slog.Warn("Operation failed, retrying", "attempt", i+1, "error", err, "delay", delay)

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return fmt.Errorf("operation interrupted: %w", errors.Join(ctx.Err(), lastErr))
		}

		delay *= 2 // Exponential backoff
	}

	return fmt.Errorf("operation failed after %d retries: %w", maxRetries, lastErr)
}

// getPackageDownloadStats scrapes the package page (packageURL, the API's
// html_url) to get actual download statistics. GitHub builds that URL itself,
// so it holds for nested names and for packages linked to a repository named
// differently, or to none.
func (gc *GHCRCollector) getPackageDownloadStats(ctx context.Context, owner, packageName, packageURL string) (int64, error) {
	slog.Debug("Starting download statistics collection", "owner", owner, "package", packageName)

	if packageURL == "" {
		return 0, fmt.Errorf("package has no html_url")
	}

	// Create request to the package page
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, packageURL, nil)
	if err != nil {
		slog.Error("Failed to create HTTP request", "owner", owner, "package", packageName, "error", err)
		return 0, fmt.Errorf("failed to create request: %w", err)
	}

	slog.Debug("Created HTTP request successfully")

	// Set headers to mimic a browser request
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Accept-Encoding", "gzip") // the only encoding decoded below
	req.Header.Set("DNT", "1")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Cache-Control", "max-age=0")
	slog.Debug("Set browser-like headers", "user_agent", req.Header.Get("User-Agent"))

	// Make the request
	slog.Debug("Making HTTP request to package page")

	resp, err := gc.client.Do(req)
	if err != nil {
		slog.Error("Failed to fetch package page", "owner", owner, "package", packageName, "url", packageURL, "error", err)
		return 0, fmt.Errorf("failed to fetch package page: %w", err)
	}

	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("Failed to close response body", "error", closeErr)
		}
	}()

	slog.Debug("Received HTTP response", "status_code", resp.StatusCode, "content_length", resp.ContentLength, "content_type", resp.Header.Get("Content-Type"))

	if resp.StatusCode != http.StatusOK {
		slog.Error("Package page returned non-OK status", "owner", owner, "package", packageName, "status_code", resp.StatusCode, "url", packageURL)
		return 0, fmt.Errorf("package page returned status %d", resp.StatusCode)
	}

	// Read the response body
	slog.Debug("Reading response body")

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Error("Failed to read response body", "owner", owner, "package", packageName, "error", err)
		return 0, fmt.Errorf("failed to read response body: %w", err)
	}

	// Handle gzip decompression if needed.
	// We explicitly request gzip via Accept-Encoding so Go's transport doesn't
	// auto-decode for us; we have to do it ourselves here.
	if resp.Header.Get("Content-Encoding") == "gzip" {
		slog.Debug("Decompressing gzipped response", "compressed_size", len(body))

		gzReader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			slog.Error("Failed to create gzip reader", "owner", owner, "package", packageName, "error", err)
			return 0, fmt.Errorf("failed to create gzip reader: %w", err)
		}

		defer func() {
			if closeErr := gzReader.Close(); closeErr != nil {
				slog.Warn("Failed to close gzip reader", "error", closeErr)
			}
		}()

		decompressedBody, err := io.ReadAll(gzReader)
		if err != nil {
			slog.Error("Failed to read decompressed body", "owner", owner, "package", packageName, "error", err)
			return 0, fmt.Errorf("failed to read decompressed body: %w", err)
		}

		slog.Debug("Gzip decompression successful", "compressed_size", len(body), "decompressed_size", len(decompressedBody))
		body = decompressedBody
	}

	bodySize := len(body)
	slog.Debug("Response body read successfully", "body_size_bytes", bodySize)

	if bodySize == 0 {
		slog.Error("Response body is empty", "owner", owner, "package", packageName, "url", packageURL)
		return 0, fmt.Errorf("response body is empty")
	}

	// Parse the HTML document
	slog.Debug("Parsing HTML document", "body_size_bytes", bodySize)

	// Simple grep-like approach: find "Total downloads" and get the next line
	htmlContent := string(body)
	lines := strings.Split(htmlContent, "\n")

	var downloadLine string

	for i, line := range lines {
		if strings.Contains(line, "Total downloads") {
			if i+1 < len(lines) {
				downloadLine = strings.TrimSpace(lines[i+1])
				slog.Debug("Found download line after 'Total downloads'", "line", downloadLine)

				break
			}
		}
	}

	if downloadLine == "" {
		slog.Error("Download statistics not found", "owner", owner, "package", packageName)

		// Log a few lines around where "Total downloads" should be for debugging
		for i, line := range lines {
			if strings.Contains(line, "download") {
				slog.Debug("Found line with 'download'", "line_number", i, "content", strings.TrimSpace(line))

				if i+1 < len(lines) {
					slog.Debug("Next line content", "line_number", i+1, "content", strings.TrimSpace(lines[i+1]))
				}
			}
		}

		return 0, fmt.Errorf("download statistics not found in package page")
	}

	slog.Debug("Found download line", "line", downloadLine)

	// Extract the title attribute which contains the full number
	// Look for title="123456" in the line (e.g., from <h3 title="123456">123K</h3>)
	titleStart := strings.Index(downloadLine, `title="`)
	if titleStart == -1 {
		slog.Error("Download count title attribute not found", "owner", owner, "package", packageName, "line", downloadLine)
		return 0, fmt.Errorf("download count title attribute not found")
	}

	titleStart += 7 // Skip 'title="'

	titleEnd := strings.Index(downloadLine[titleStart:], `"`)
	if titleEnd == -1 {
		slog.Error("Download count title attribute malformed", "owner", owner, "package", packageName, "line", downloadLine)
		return 0, fmt.Errorf("download count title attribute malformed")
	}

	title := downloadLine[titleStart : titleStart+titleEnd]
	slog.Debug("Extracted title attribute", "title", title)

	// Parse the download count from the title attribute
	downloadCount, err := strconv.ParseInt(title, 10, 64)
	if err != nil {
		slog.Error("Failed to parse download count", "owner", owner, "package", packageName, "title", title, "error", err)
		return 0, fmt.Errorf("failed to parse download count %s: %w", title, err)
	}

	slog.Debug("Successfully extracted download statistics", "owner", owner, "package", packageName, "download_count", downloadCount, "raw_title", title)

	return downloadCount, nil
}

// ownerPackagesPerPage is the API maximum page size. A shorter page is the last one.
const ownerPackagesPerPage = 100

// maxOwnerPackagePages bounds discovery if the API keeps returning full pages.
const maxOwnerPackagePages = 100

// getOwnerPackages retrieves all packages for a given owner, every page of them
func (gc *GHCRCollector) getOwnerPackages(ctx context.Context, owner string) ([]GHCRPackageResponse, error) {
	slog.Debug("Getting packages for owner", "owner", owner)

	var packages []GHCRPackageResponse

	for page := 1; page <= maxOwnerPackagePages; page++ {
		pagePackages, err := gc.getOwnerPackagesPage(ctx, owner, page)
		if err != nil {
			return nil, err
		}

		packages = append(packages, pagePackages...)

		if len(pagePackages) < ownerPackagesPerPage {
			slog.Debug("Retrieved packages for owner", "owner", owner, "package_count", len(packages))

			return packages, nil
		}
	}

	return nil, fmt.Errorf("owner %s has more than %d package pages", owner, maxOwnerPackagePages)
}

// getOwnerPackagesPage retrieves one page of an owner's packages
func (gc *GHCRCollector) getOwnerPackagesPage(ctx context.Context, owner string, page int) ([]GHCRPackageResponse, error) {
	// makeGitHubAPIRequest falls back to the /orgs/ endpoint itself
	resp, err := gc.makeGitHubAPIRequest(ctx, fmt.Sprintf("/users/%s/packages?package_type=container&per_page=%d&page=%d",
		owner, ownerPackagesPerPage, page))
	if err != nil {
		return nil, fmt.Errorf("failed to get packages for owner %s: %w", owner, err)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("Error closing response body", "error", err)
		}
	}()

	var packages []GHCRPackageResponse
	if err := json.NewDecoder(resp.Body).Decode(&packages); err != nil {
		return nil, fmt.Errorf("failed to decode packages response: %w", err)
	}

	return packages, nil
}

// Stop stops the collector
func (gc *GHCRCollector) Stop() {
	slog.Info("Stopping GHCR collector...")
	// No cleanup needed for HTTP client
}
