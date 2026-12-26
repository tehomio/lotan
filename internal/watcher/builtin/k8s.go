package builtin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/tehomio/lotan/internal/watcher"
)

const (
	defaultInClusterTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	defaultInClusterCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	defaultPodLogTailLines    = 100
	maxPodLogTailLines        = 1000
)

// K8sConfig configures the pure-Go Kubernetes REST client. When APIServer is
// empty, KubeconfigPath (or in-cluster KUBERNETES_SERVICE_HOST/PORT + service
// account token/CA) is used.
type K8sConfig struct {
	APIServer      string
	Token          string
	TokenFile      string
	CAFile         string
	KubeconfigPath string
	HTTPClient     *http.Client
}

// K8sPlugin is a pure-Go Kubernetes REST plugin (zero client-go, zero kubectl
// exec) implementing ProbePlugin (pods CrashLoopBackOff/OOMKilled and Flux/VSO
// CRD health), LogQueryPlugin (pod logs), and ChangeProvider (Flux
// Kustomization/HelmRelease lastAppliedRevision and VSO
// VaultStaticSecret/VaultDynamicSecret sync/rotation transitions).
type K8sPlugin struct {
	cfg K8sConfig
}

var (
	_ watcher.ProbePlugin    = (*K8sPlugin)(nil)
	_ watcher.LogQueryPlugin = (*K8sPlugin)(nil)
	_ watcher.ChangeProvider = (*K8sPlugin)(nil)
)

// NewK8sPlugin constructs a K8sPlugin with cfg.
func NewK8sPlugin(cfg K8sConfig) *K8sPlugin {
	return &K8sPlugin{cfg: cfg}
}

// Name implements watcher.Plugin.
func (p *K8sPlugin) Name() string { return "k8s" }

type k8sResolvedClient struct {
	apiServer string
	token     string
	hc        *http.Client
}

func (p *K8sPlugin) resolveClient(ctx context.Context, endpointOverride string) (*k8sResolvedClient, error) {
	if p.cfg.APIServer != "" || endpointOverride != "" {
		cfgServer := strings.TrimRight(p.cfg.APIServer, "/")
		server := cfgServer
		if override := strings.TrimRight(endpointOverride, "/"); override != "" {
			if (p.cfg.Token != "" || p.cfg.TokenFile != "") && override != cfgServer {
				return nil, errors.New("k8s: refusing to send configured credentials to endpoint override")
			}
			server = override
		}
		if err := validateK8sAPIServerURL(server); err != nil {
			return nil, err
		}
		tok := p.cfg.Token
		if tok == "" && p.cfg.TokenFile != "" {
			t, err := watcher.ResolveFile(ctx, p.cfg.TokenFile)
			if err != nil {
				return nil, fmt.Errorf("k8s: read token file: %w", err)
			}
			tok = t
		}
		hc := p.cfg.HTTPClient
		if hc == nil {
			var err error
			hc, err = buildK8sHTTPClient(p.cfg.CAFile, nil, nil, nil)
			if err != nil {
				return nil, err
			}
		}
		return &k8sResolvedClient{apiServer: server, token: tok, hc: hc}, nil
	}

	if p.cfg.KubeconfigPath != "" {
		return loadKubeconfigClient(ctx, p.cfg.KubeconfigPath, p.cfg.HTTPClient)
	}

	// In-cluster configuration.
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("k8s: neither api_server, kubeconfig, nor in-cluster KUBERNETES_SERVICE_HOST/PORT is configured")
	}
	tokenFile := p.cfg.TokenFile
	if tokenFile == "" {
		tokenFile = defaultInClusterTokenFile
	}
	tok, err := watcher.ResolveFile(ctx, tokenFile)
	if err != nil {
		return nil, fmt.Errorf("k8s: in-cluster token: %w", err)
	}
	caFile := p.cfg.CAFile
	if caFile == "" {
		caFile = defaultInClusterCAFile
	}
	hc := p.cfg.HTTPClient
	if hc == nil {
		hc, err = buildK8sHTTPClient(caFile, nil, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	server := fmt.Sprintf("https://%s:%s", host, port)
	if strings.Contains(host, ":") {
		server = fmt.Sprintf("https://[%s]:%s", host, port)
	}
	return &k8sResolvedClient{apiServer: server, token: tok, hc: hc}, nil
}

type kubeconfigDoc struct {
	CurrentContext string `yaml:"current-context"`
	Contexts       []struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster string `yaml:"cluster"`
			User    string `yaml:"user"`
		} `yaml:"context"`
	} `yaml:"contexts"`
	Clusters []struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server                   string `yaml:"server"`
			CertificateAuthority     string `yaml:"certificate-authority"`
			CertificateAuthorityData string `yaml:"certificate-authority-data"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Users []struct {
		Name string `yaml:"name"`
		User struct {
			Token                 string `yaml:"token"`
			ClientCertificate     string `yaml:"client-certificate"`
			ClientCertificateData string `yaml:"client-certificate-data"`
			ClientKey             string `yaml:"client-key"`
			ClientKeyData         string `yaml:"client-key-data"`
		} `yaml:"user"`
	} `yaml:"users"`
}

func loadKubeconfigClient(ctx context.Context, path string, overrideHC *http.Client) (*k8sResolvedClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := watcher.ReadFileCapped(path, 256<<10)
	if err != nil {
		return nil, fmt.Errorf("k8s: read kubeconfig: %w", err)
	}
	var doc kubeconfigDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("k8s: parse kubeconfig: %w", err)
	}
	var clusterName, userName string
	for _, c := range doc.Contexts {
		if c.Name == doc.CurrentContext || (doc.CurrentContext == "" && clusterName == "") {
			clusterName = c.Context.Cluster
			userName = c.Context.User
			if c.Name == doc.CurrentContext {
				break
			}
		}
	}
	var server, caFile string
	var caPEM []byte
	for _, cl := range doc.Clusters {
		if cl.Name == clusterName {
			server = strings.TrimRight(cl.Cluster.Server, "/")
			caFile = cl.Cluster.CertificateAuthority
			if cl.Cluster.CertificateAuthorityData != "" {
				caPEM, err = base64.StdEncoding.DecodeString(cl.Cluster.CertificateAuthorityData)
				if err != nil {
					return nil, fmt.Errorf("k8s: decode kubeconfig CA data: %w", err)
				}
			}
			break
		}
	}
	if server == "" {
		return nil, errors.New("k8s: kubeconfig has no cluster server for current context")
	}
	if err := validateK8sAPIServerURL(server); err != nil {
		return nil, err
	}

	var token string
	var certPEM, keyPEM []byte
	for _, u := range doc.Users {
		if u.Name == userName {
			token = strings.TrimSpace(u.User.Token)
			if u.User.ClientCertificateData != "" {
				certPEM, err = base64.StdEncoding.DecodeString(u.User.ClientCertificateData)
				if err != nil {
					return nil, fmt.Errorf("k8s: decode client cert: %w", err)
				}
			} else if u.User.ClientCertificate != "" {
				certPEM, err = watcher.ReadFileCapped(u.User.ClientCertificate, 64<<10)
				if err != nil {
					return nil, fmt.Errorf("k8s: read client cert: %w", err)
				}
			}
			if u.User.ClientKeyData != "" {
				keyPEM, err = base64.StdEncoding.DecodeString(u.User.ClientKeyData)
				if err != nil {
					return nil, fmt.Errorf("k8s: decode client key: %w", err)
				}
			} else if u.User.ClientKey != "" {
				keyPEM, err = watcher.ReadFileCapped(u.User.ClientKey, 64<<10)
				if err != nil {
					return nil, fmt.Errorf("k8s: read client key: %w", err)
				}
			}
			break
		}
	}

	hc := overrideHC
	if hc == nil {
		hc, err = buildK8sHTTPClient(caFile, caPEM, certPEM, keyPEM)
		if err != nil {
			return nil, err
		}
	}
	return &k8sResolvedClient{apiServer: server, token: token, hc: hc}, nil
}

func validateK8sAPIServerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("k8s: invalid api_server URL %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil && ip.Unmap().IsLoopback() {
			return nil
		}
		return fmt.Errorf("k8s: api_server must use https (got %q)", u.Scheme)
	default:
		return fmt.Errorf("k8s: unsupported api_server scheme %q", u.Scheme)
	}
}

func buildK8sHTTPClient(caFile string, caPEM, certPEM, keyPEM []byte) (*http.Client, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" && len(caPEM) == 0 {
		var err error
		caPEM, err = watcher.ReadFileCapped(caFile, 256<<10)
		if err != nil {
			return nil, fmt.Errorf("k8s: read CA file: %w", err)
		}
	}
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("k8s: failed to parse CA certificate PEM")
		}
		tlsCfg.RootCAs = pool
	}
	if len(certPEM) > 0 && len(keyPEM) > 0 {
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, fmt.Errorf("k8s: load client keypair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	return &http.Client{Timeout: defaultHTTPTimeout, Transport: tr}, nil
}

func (c *k8sResolvedClient) get(ctx context.Context, path string, secrets []string) (int, []byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiServer+path, nil)
	if err != nil {
		return 0, nil, false, fmt.Errorf("k8s: build request: %s", watcher.ScrubError(err, secrets...))
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, false, fmt.Errorf("k8s: request %s failed: %s", path, watcher.ScrubError(err, secrets...))
	}
	defer func() { _ = resp.Body.Close() }()
	body, trunc, err := readBodyCapped(resp.Body, maxHTTPBodyBytes)
	if err != nil {
		return resp.StatusCode, nil, trunc, fmt.Errorf("k8s: read response: %s", watcher.ScrubError(err, secrets...))
	}
	return resp.StatusCode, body, trunc, nil
}

// Probe implements watcher.ProbePlugin.
func (p *K8sPlugin) Probe(ctx context.Context, req watcher.ProbeRequest) (watcher.ProbeResult, error) {
	start := time.Now()
	client, err := p.resolveClient(ctx, req.Endpoint)
	if err != nil {
		return watcher.ProbeResult{}, err
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, client.token)

	checkKind := strings.ToLower(paramString(req.Params, "check_kind"))
	if checkKind == "" {
		checkKind = "pods"
	}
	namespaces := paramStringSlice(req.Params, "namespaces")
	if ns := paramString(req.Params, "namespace"); ns != "" && len(namespaces) == 0 {
		namespaces = []string{ns}
	}

	var issues []map[string]any
	switch checkKind {
	case "pods":
		podIssues, err := p.probePods(ctx, client, namespaces, secrets)
		if err != nil {
			return watcher.ProbeResult{}, err
		}
		issues = append(issues, podIssues...)
	case "flux_and_vso":
		crdIssues, err := p.probeFluxAndVSO(ctx, client, namespaces, secrets)
		if err != nil {
			return watcher.ProbeResult{}, err
		}
		issues = append(issues, crdIssues...)
	case "all":
		podIssues, err := p.probePods(ctx, client, namespaces, secrets)
		if err != nil {
			return watcher.ProbeResult{}, err
		}
		crdIssues, err := p.probeFluxAndVSO(ctx, client, namespaces, secrets)
		if err != nil {
			return watcher.ProbeResult{}, err
		}
		issues = append(issues, podIssues...)
		issues = append(issues, crdIssues...)
	default:
		return watcher.ProbeResult{}, fmt.Errorf("k8s probe: unsupported check_kind %q", checkKind)
	}

	if len(issues) > 0 {
		ev, trunc := watcher.ScrubEvidence(map[string]any{
			"check_kind": checkKind,
			"namespaces": namespaces,
			"issues":     issues,
		}, secrets...)
		return watcher.ProbeResult{
			Status:          watcher.StatusFailing,
			Summary:         watcher.ScrubSummary(fmt.Sprintf("k8s %s check found %d unhealthy resource(s)", checkKind, len(issues)), secrets...),
			FingerprintHint: fmt.Sprintf("k8s-%s-%d", checkKind, len(issues)),
			EvidenceJSON:    ev,
			Truncated:       trunc,
			Duration:        time.Since(start),
		}, nil
	}

	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"check_kind": checkKind,
		"namespaces": namespaces,
		"issues":     0,
	}, secrets...)
	return watcher.ProbeResult{
		Status:       watcher.StatusOK,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("k8s %s check healthy", checkKind), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
		Duration:     time.Since(start),
	}, nil
}

type k8sPodList struct {
	Items []struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Status struct {
			Phase             string `json:"phase"`
			ContainerStatuses []struct {
				Name         string `json:"name"`
				RestartCount int    `json:"restartCount"`
				State        struct {
					Waiting *struct {
						Reason  string `json:"reason"`
						Message string `json:"message"`
					} `json:"waiting"`
					Terminated *struct {
						Reason   string `json:"reason"`
						ExitCode int    `json:"exitCode"`
					} `json:"terminated"`
				} `json:"state"`
				LastState struct {
					Terminated *struct {
						Reason   string `json:"reason"`
						ExitCode int    `json:"exitCode"`
					} `json:"terminated"`
				} `json:"lastState"`
			} `json:"containerStatuses"`
		} `json:"status"`
	} `json:"items"`
}

func (p *K8sPlugin) probePods(ctx context.Context, client *k8sResolvedClient, namespaces []string, secrets []string) ([]map[string]any, error) {
	paths := []string{"/api/v1/pods"}
	if len(namespaces) > 0 {
		paths = make([]string, 0, len(namespaces))
		for _, ns := range namespaces {
			paths = append(paths, "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods")
		}
	}

	var issues []map[string]any
	for _, path := range paths {
		status, body, _, err := client.get(ctx, path, secrets)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("k8s: GET %s returned HTTP %d", path, status)
		}
		var list k8sPodList
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("k8s: decode pods: %w", err)
		}
		for _, pod := range list.Items {
			unhealthy := false
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.State.Waiting != nil && isBadContainerReason(cs.State.Waiting.Reason) {
					unhealthy = true
					issues = append(issues, map[string]any{
						"kind":      "Pod",
						"namespace": pod.Metadata.Namespace,
						"name":      pod.Metadata.Name,
						"container": cs.Name,
						"reason":    cs.State.Waiting.Reason,
						"message":   cs.State.Waiting.Message,
						"restarts":  cs.RestartCount,
					})
				} else if cs.State.Terminated != nil && cs.State.Terminated.Reason == "OOMKilled" {
					unhealthy = true
					issues = append(issues, map[string]any{
						"kind":      "Pod",
						"namespace": pod.Metadata.Namespace,
						"name":      pod.Metadata.Name,
						"container": cs.Name,
						"reason":    "OOMKilled",
						"exit_code": cs.State.Terminated.ExitCode,
						"restarts":  cs.RestartCount,
					})
				} else if cs.LastState.Terminated != nil && cs.LastState.Terminated.Reason == "OOMKilled" && cs.RestartCount > 0 {
					unhealthy = true
					issues = append(issues, map[string]any{
						"kind":      "Pod",
						"namespace": pod.Metadata.Namespace,
						"name":      pod.Metadata.Name,
						"container": cs.Name,
						"reason":    "OOMKilled",
						"restarts":  cs.RestartCount,
					})
				}
			}
			if !unhealthy && strings.EqualFold(pod.Status.Phase, "Failed") {
				issues = append(issues, map[string]any{
					"kind":      "Pod",
					"namespace": pod.Metadata.Namespace,
					"name":      pod.Metadata.Name,
					"reason":    "PodFailed",
				})
			}
		}
	}
	return issues, nil
}

func isBadContainerReason(reason string) bool {
	switch reason {
	case "CrashLoopBackOff", "OOMKilled", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError":
		return true
	default:
		return false
	}
}

type k8sCRDList struct {
	Items []k8sCRDItem `json:"items"`
}

type k8sCRDItem struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Status struct {
		LastAppliedRevision string `json:"lastAppliedRevision"`
		LastGeneration      int64  `json:"lastGeneration"`
		SecretMAC           string `json:"secretMAC"`
		LastRenewalTime     int64  `json:"lastRenewalTime"`
		LastRotation        string `json:"lastRotation"`
		History             []struct {
			ChartVersion    string `json:"chartVersion"`
			Digest          string `json:"digest"`
			LastDeployed    string `json:"lastDeployed"`
			LastReconciled  string `json:"lastReconciled"`
			FirstReconciled string `json:"firstReconciled"`
		} `json:"history"`
		Conditions []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			Reason             string `json:"reason"`
			Message            string `json:"message"`
			LastTransitionTime string `json:"lastTransitionTime"`
		} `json:"conditions"`
	} `json:"status"`
}

type crdTarget struct {
	kind     string
	apiPath  string // e.g. "/apis/kustomize.toolkit.fluxcd.io/v1"
	resource string // e.g. "kustomizations"
	condType string // "Ready" or "Healthy" / "SecretSynced"
}

var fluxAndVSOTargets = []crdTarget{
	{kind: "flux.kustomization", apiPath: "/apis/kustomize.toolkit.fluxcd.io/v1", resource: "kustomizations", condType: "Ready"},
	{kind: "flux.helmrelease", apiPath: "/apis/helm.toolkit.fluxcd.io/v2", resource: "helmreleases", condType: "Ready"},
	{kind: "vso.vaultstaticsecret", apiPath: "/apis/secrets.hashicorp.com/v1beta1", resource: "vaultstaticsecrets", condType: "SecretSynced"},
	{kind: "vso.vaultdynamicsecret", apiPath: "/apis/secrets.hashicorp.com/v1beta1", resource: "vaultdynamicsecrets", condType: "SecretSynced"},
}

func (p *K8sPlugin) probeFluxAndVSO(ctx context.Context, client *k8sResolvedClient, namespaces []string, secrets []string) ([]map[string]any, error) {
	var issues []map[string]any
	for _, target := range fluxAndVSOTargets {
		items, err := listCRDItems(ctx, client, target, namespaces, secrets)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			for _, cond := range item.Status.Conditions {
				if (cond.Type == target.condType || cond.Type == "Ready" || cond.Type == "Healthy") && !strings.EqualFold(cond.Status, "True") {
					issues = append(issues, map[string]any{
						"kind":      target.kind,
						"namespace": item.Metadata.Namespace,
						"name":      item.Metadata.Name,
						"condition": cond.Type,
						"status":    cond.Status,
						"reason":    cond.Reason,
						"message":   cond.Message,
					})
					break
				}
			}
		}
	}
	return issues, nil
}

func listCRDItems(ctx context.Context, client *k8sResolvedClient, target crdTarget, namespaces []string, secrets []string) ([]k8sCRDItem, error) {
	var paths []string
	if len(namespaces) == 0 {
		paths = []string{target.apiPath + "/" + target.resource}
	} else {
		for _, ns := range namespaces {
			paths = append(paths, target.apiPath+"/namespaces/"+url.PathEscape(ns)+"/"+target.resource)
		}
	}
	var all []k8sCRDItem
	for _, path := range paths {
		status, body, _, err := client.get(ctx, path, secrets)
		if err != nil {
			return nil, err
		}
		if status == http.StatusNotFound {
			continue
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("k8s: GET %s returned HTTP %d", path, status)
		}
		var list k8sCRDList
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("k8s: decode %s: %w", target.kind, err)
		}
		all = append(all, list.Items...)
	}
	return all, nil
}

// QueryLogs implements watcher.LogQueryPlugin by reading pod logs over the
// Kubernetes REST API (/api/v1/namespaces/{ns}/pods/{pod}/log).
func (p *K8sPlugin) QueryLogs(ctx context.Context, req watcher.LogQueryRequest) (watcher.LogQueryResult, error) {
	client, err := p.resolveClient(ctx, req.Endpoint)
	if err != nil {
		return watcher.LogQueryResult{}, err
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, client.token)

	ns := paramString(req.Params, "namespace")
	pod := paramString(req.Params, "pod")
	container := paramString(req.Params, "container")
	if ns == "" || pod == "" {
		return watcher.LogQueryResult{}, errors.New("k8s log_query: namespace and pod params are required")
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultPodLogTailLines
	}
	if limit > maxPodLogTailLines {
		limit = maxPodLogTailLines
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 || maxBytes > watcher.MaxEvidenceBytes {
		maxBytes = watcher.MaxEvidenceBytes
	}

	qs := url.Values{}
	qs.Set("tailLines", strconv.Itoa(limit))
	qs.Set("timestamps", "true")
	if container != "" {
		qs.Set("container", container)
	}
	if !req.Start.IsZero() {
		secs := int(time.Since(req.Start).Seconds())
		if secs > 0 {
			qs.Set("sinceSeconds", strconv.Itoa(secs))
		}
	}

	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log?%s", url.PathEscape(ns), url.PathEscape(pod), qs.Encode())
	status, body, bodyTrunc, err := client.get(ctx, path, secrets)
	if err != nil {
		return watcher.LogQueryResult{}, err
	}
	if status != http.StatusOK {
		return watcher.LogQueryResult{}, fmt.Errorf("k8s log_query: HTTP %d: %s", status, watcher.ScrubSummary(string(body), secrets...))
	}

	rawLines := strings.Split(strings.TrimRight(string(body), "\n"), "\n")
	var entries []watcher.LogEntry
	totalBytes := 0
	truncated := bodyTrunc
	labels := map[string]string{"namespace": ns, "pod": pod}
	if container != "" {
		labels["container"] = container
	}

	for _, rawLine := range rawLines {
		if rawLine == "" {
			continue
		}
		if len(entries) >= limit {
			truncated = true
			break
		}
		var ts time.Time
		msg := rawLine
		if sp := strings.IndexByte(rawLine, ' '); sp > 0 {
			if parsed, perr := time.Parse(time.RFC3339Nano, rawLine[:sp]); perr == nil {
				ts = parsed.UTC()
				msg = rawLine[sp+1:]
			}
		}
		line := watcher.ScrubText(msg, secrets...)
		if totalBytes+len(line) > maxBytes {
			remaining := maxBytes - totalBytes
			if remaining > 0 {
				entries = append(entries, watcher.LogEntry{
					Timestamp: ts,
					Line:      watcher.TruncateUTF8(line, remaining),
					Labels:    labels,
				})
			}
			truncated = true
			break
		}
		totalBytes += len(line)
		entries = append(entries, watcher.LogEntry{
			Timestamp: ts,
			Line:      line,
			Labels:    labels,
		})
	}

	ev, evTrunc := watcher.ScrubEvidence(map[string]any{
		"namespace": ns,
		"pod":       pod,
		"container": container,
		"count":     len(entries),
		"truncated": truncated,
		"entries":   entries,
	}, secrets...)
	return watcher.LogQueryResult{
		Entries:      entries,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("k8s pod %s/%s returned %d log line(s)", ns, pod, len(entries)), secrets...),
		EvidenceJSON: ev,
		Truncated:    truncated || evTrunc,
	}, nil
}

// QueryChanges implements watcher.ChangeProvider by inspecting Flux
// Kustomization/HelmRelease lastAppliedRevision transitions and VSO
// VaultStaticSecret/VaultDynamicSecret sync/rotation transitions within
// [req.Since, req.Until].
func (p *K8sPlugin) QueryChanges(ctx context.Context, req watcher.ChangeQueryRequest) (watcher.ChangeQueryResult, error) {
	client, err := p.resolveClient(ctx, req.Endpoint)
	if err != nil {
		return watcher.ChangeQueryResult{}, err
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, client.token)

	until := req.Until
	if until.IsZero() {
		until = time.Now().UTC()
	}
	since := req.Since
	if since.IsZero() {
		since = until.Add(-60 * time.Minute)
	}
	namespaces := req.Namespaces
	if len(namespaces) == 0 {
		namespaces = paramStringSlice(req.Params, "namespaces")
	}

	var changes []watcher.ChangeRecord
	for _, target := range fluxAndVSOTargets {
		items, err := listCRDItems(ctx, client, target, namespaces, secrets)
		if err != nil {
			return watcher.ChangeQueryResult{}, err
		}
		for _, item := range items {
			rec, ok := extractCRDChange(target.kind, item, since, until, secrets)
			if ok {
				changes = append(changes, rec)
			}
		}
	}

	sort.Slice(changes, func(i, j int) bool {
		return changes[i].Timestamp.After(changes[j].Timestamp)
	})

	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"since":   since.UTC().Format(time.RFC3339),
		"until":   until.UTC().Format(time.RFC3339),
		"count":   len(changes),
		"changes": changes,
	}, secrets...)
	return watcher.ChangeQueryResult{
		Changes:      changes,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("k8s change query found %d recent transition(s)", len(changes)), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

func extractCRDChange(kind string, item k8sCRDItem, since, until time.Time, secrets []string) (watcher.ChangeRecord, bool) {
	var ts time.Time
	var rev string
	var summary string

	switch kind {
	case "flux.kustomization", "flux.helmrelease":
		rev = item.Status.LastAppliedRevision
		if rev == "" && len(item.Status.History) > 0 {
			h := item.Status.History[0]
			rev = h.ChartVersion
			if h.Digest != "" {
				rev += "@" + h.Digest
			}
			for _, rawTS := range []string{h.LastDeployed, h.LastReconciled} {
				if rawTS == "" {
					continue
				}
				if parsed, err := time.Parse(time.RFC3339, rawTS); err == nil && parsed.After(ts) {
					ts = parsed.UTC()
				}
			}
		}
		for _, c := range item.Status.Conditions {
			if c.Type == "Ready" && c.LastTransitionTime != "" {
				if parsed, err := time.Parse(time.RFC3339, c.LastTransitionTime); err == nil && parsed.After(ts) {
					ts = parsed.UTC()
				}
			}
		}
		if ts.IsZero() || ts.Before(since) || ts.After(until) {
			return watcher.ChangeRecord{}, false
		}
		summary = fmt.Sprintf("%s %s/%s applied revision %s", kind, item.Metadata.Namespace, item.Metadata.Name, rev)

	case "vso.vaultstaticsecret", "vso.vaultdynamicsecret":
		if item.Status.LastRotation != "" {
			if parsed, err := time.Parse(time.RFC3339, item.Status.LastRotation); err == nil {
				ts = parsed.UTC()
			}
		}
		if ts.IsZero() && item.Status.LastRenewalTime > 0 {
			ts = time.Unix(item.Status.LastRenewalTime, 0).UTC()
		}
		for _, c := range item.Status.Conditions {
			if (c.Type == "SecretSynced" || c.Type == "Healthy" || c.Type == "Ready") && c.LastTransitionTime != "" {
				if parsed, err := time.Parse(time.RFC3339, c.LastTransitionTime); err == nil && parsed.After(ts) {
					ts = parsed.UTC()
				}
			}
		}
		if ts.IsZero() || ts.Before(since) || ts.After(until) {
			return watcher.ChangeRecord{}, false
		}
		if item.Status.LastGeneration > 0 {
			rev = fmt.Sprintf("gen:%d", item.Status.LastGeneration)
		}
		summary = fmt.Sprintf("%s %s/%s synced/rotated", kind, item.Metadata.Namespace, item.Metadata.Name)
	default:
		return watcher.ChangeRecord{}, false
	}

	return watcher.ChangeRecord{
		Kind:      kind,
		Namespace: item.Metadata.Namespace,
		Name:      item.Metadata.Name,
		Revision:  watcher.ScrubText(rev, secrets...),
		Summary:   watcher.ScrubSummary(summary, secrets...),
		Timestamp: ts,
	}, true
}
