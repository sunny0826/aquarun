package architecture

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

type TopologySpec struct {
	SchemaVersion        string            `json:"schema_version"`
	TrustZones           []TrustZone       `json:"trust_zones"`
	Nodes                []TopologyNode    `json:"nodes"`
	Links                []TopologyLink    `json:"links"`
	StorageContracts     []StorageContract `json:"storage_contracts"`
	AllowedExternalHosts []string          `json:"allowed_external_hosts"`
	AllowedXMLDTDHosts   []string          `json:"allowed_xml_dtd_hosts"`
}

type TrustZone struct {
	ID                string `json:"id"`
	Description       string `json:"description"`
	PrivilegeBoundary string `json:"privilege_boundary"`
}

type TopologyNode struct {
	ID                       string `json:"id"`
	Zone                     string `json:"zone"`
	Kind                     string `json:"kind"`
	Source                   string `json:"source"`
	LabelPrefix              string `json:"label_prefix,omitempty"`
	SessionType              string `json:"session_type,omitempty"`
	BindHost                 string `json:"bind_host,omitempty"`
	Host                     string `json:"host,omitempty"`
	Scheme                   string `json:"scheme,omitempty"`
	Port                     int    `json:"port,omitempty"`
	TunnelPort               int    `json:"tunnel_port,omitempty"`
	Mode                     string `json:"mode,omitempty"`
	AuthorizedKeyRestriction string `json:"authorized_key_restriction,omitempty"`
}

type TopologyLink struct {
	ID               string   `json:"id"`
	From             string   `json:"from"`
	To               string   `json:"to"`
	Protocol         string   `json:"protocol"`
	BindScope        string   `json:"bind_scope"`
	Host             string   `json:"host,omitempty"`
	Port             int      `json:"port,omitempty"`
	LocalForwardPort int      `json:"local_forward_port,omitempty"`
	SecurityControls []string `json:"security_controls,omitempty"`
}

type StorageContract struct {
	ID              string   `json:"id"`
	Zone            string   `json:"zone"`
	Path            string   `json:"path"`
	Subdirs         []string `json:"subdirs,omitempty"`
	Perm            string   `json:"perm,omitempty"`
	DirPerm         string   `json:"dir_perm,omitempty"`
	Format          string   `json:"format,omitempty"`
	FallbackPath    string   `json:"fallback_path,omitempty"`
	ForbidTmpdir    bool     `json:"forbid_tmpdir,omitempty"`
	NoFollowSymlink bool     `json:"no_follow_symlink,omitempty"`
	RingLimit       int      `json:"ring_limit,omitempty"`
	RedactsSecrets  bool     `json:"redacts_secrets,omitempty"`
	EnvKeys         []string `json:"env_keys,omitempty"`
	Sha256Verified  bool     `json:"sha256_verified,omitempty"`
}

type DeploymentSpec struct {
	SchemaVersion            string                   `json:"schema_version"`
	Module                   string                   `json:"module"`
	GoVersion                string                   `json:"go_version"`
	MaxExternalDependencies  int                      `json:"max_external_dependencies"`
	ForbidReplaceDirectives  bool                     `json:"forbid_replace_directives"`
	BuildTargets             []BuildTarget            `json:"build_targets"`
	ReleaseContract          ReleaseContract          `json:"release_contract"`
	CIContract               CIContract               `json:"ci_contract"`
	CompositeActionContract  CompositeActionContract  `json:"composite_action_contract"`
	RepositoryClassification RepositoryClassification `json:"repository_classification"`
}

type BuildTarget struct {
	Goos       string `json:"goos"`
	Goarch     string `json:"goarch"`
	CGOEnabled bool   `json:"cgo_enabled"`
	Entrypoint string `json:"entrypoint"`
}

type ReleaseContract struct {
	Workflow          string   `json:"workflow"`
	TagPattern        string   `json:"tag_pattern"`
	ArchiveTemplate   string   `json:"archive_template"`
	ArchiveMembers    []string `json:"archive_members"`
	ChecksumFile      string   `json:"checksum_file"`
	ChecksumAlgorithm string   `json:"checksum_algorithm"`
	InstallerScript   string   `json:"installer_script"`
}

type CIContract struct {
	Workflow                   string   `json:"workflow"`
	MatrixOS                   []string `json:"matrix_os"`
	SelfHostedLabels           []string `json:"self_hosted_labels"`
	ForkPRMustNotUseSelfHosted bool     `json:"fork_pr_must_not_use_self_hosted"`
	RequiredCommands           []string `json:"required_commands"`
}

type CompositeActionContract struct {
	File                       string   `json:"file"`
	Using                      string   `json:"using"`
	Inputs                     []string `json:"inputs"`
	Outputs                    []string `json:"outputs"`
	DefaultUnavailableExitCode int      `json:"default_unavailable_exit_code"`
	MustUnsetTokenAfterInstall string   `json:"must_unset_token_after_install"`
}

type RepositoryClassification struct {
	ProseDocs         []string `json:"prose_docs"`
	LegalFiles        []string `json:"legal_files"`
	EmbeddedAssets    []string `json:"embedded_assets"`
	ArchitectureSpecs []string `json:"architecture_specs"`
	CodeFiles         []string `json:"code_files"`
	CodeDirs          []string `json:"code_dirs"`
}

type GovernanceSpec struct {
	SchemaVersion        string            `json:"schema_version"`
	HorizonYears         int               `json:"horizon_years"`
	AllowedGoDirectives  []string          `json:"allowed_go_directives"`
	AllowedShebangPrefix string            `json:"allowed_shebang_prefix"`
	ExitCodeContracts    map[string]string `json:"exit_code_contracts"`
	CLISubcommands       []string          `json:"cli_subcommands"`
	RunnerSubcommands    []string          `json:"runner_subcommands"`
	Rules                []GovernanceRule  `json:"rules"`
}

type GovernanceRule struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	EnforcedBy string `json:"enforced_by"`
}

func decodeStrict(path string, dst any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode %s: unexpected trailing data", path)
	}
	return nil
}

func LoadTopology(path string) (*TopologySpec, error) {
	var spec TopologySpec
	if err := decodeStrict(path, &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func LoadDeployment(path string) (*DeploymentSpec, error) {
	var spec DeploymentSpec
	if err := decodeStrict(path, &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func LoadGovernance(path string) (*GovernanceSpec, error) {
	var spec GovernanceSpec
	if err := decodeStrict(path, &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "::1"
}

func ValidateTopology(spec *TopologySpec) error {
	if spec == nil {
		return errors.New("topology spec is nil")
	}
	if strings.TrimSpace(spec.SchemaVersion) == "" {
		return errors.New("topology schema_version must not be empty")
	}
	zones := map[string]bool{}
	for _, zone := range spec.TrustZones {
		if strings.TrimSpace(zone.ID) == "" {
			return errors.New("trust zone id must not be empty")
		}
		if zones[zone.ID] {
			return fmt.Errorf("duplicate trust zone id %q", zone.ID)
		}
		zones[zone.ID] = true
	}
	externalHosts := map[string]bool{}
	for _, host := range spec.AllowedExternalHosts {
		normalized := strings.ToLower(strings.TrimSpace(host))
		if normalized == "" {
			return errors.New("allowed external host must not be empty")
		}
		if externalHosts[normalized] {
			return fmt.Errorf("duplicate allowed external host %q", host)
		}
		externalHosts[normalized] = true
	}
	nodes := map[string]bool{}
	for _, node := range spec.Nodes {
		if strings.TrimSpace(node.ID) == "" {
			return errors.New("node id must not be empty")
		}
		if nodes[node.ID] {
			return fmt.Errorf("duplicate node id %q", node.ID)
		}
		if !zones[node.Zone] {
			return fmt.Errorf("node %q references undefined trust zone %q", node.ID, node.Zone)
		}
		if node.Zone == "loopback" && !isLoopbackHost(node.BindHost) {
			return fmt.Errorf("loopback node %q must bind a loopback host, got %q", node.ID, node.BindHost)
		}
		if node.Zone == "external_github" {
			if node.Scheme != "https" || node.Port != 443 {
				return fmt.Errorf("external_github node %q must use https on port 443, got %s:%d", node.ID, node.Scheme, node.Port)
			}
			if !externalHosts[strings.ToLower(strings.TrimSpace(node.Host))] {
				return fmt.Errorf("external_github node %q host %q is not declared in allowed_external_hosts", node.ID, node.Host)
			}
		}
		nodes[node.ID] = true
	}
	links := map[string]bool{}
	for _, link := range spec.Links {
		if strings.TrimSpace(link.ID) == "" {
			return errors.New("link id must not be empty")
		}
		if links[link.ID] {
			return fmt.Errorf("duplicate link id %q", link.ID)
		}
		if !nodes[link.From] {
			return fmt.Errorf("link %q references undefined source node %q", link.ID, link.From)
		}
		if !nodes[link.To] {
			return fmt.Errorf("link %q references undefined target node %q", link.ID, link.To)
		}
		if link.BindScope == "loopback" && !isLoopbackHost(link.Host) {
			return fmt.Errorf("loopback link %q must use a loopback host, got %q", link.ID, link.Host)
		}
		links[link.ID] = true
	}
	contracts := map[string]bool{}
	for _, contract := range spec.StorageContracts {
		if strings.TrimSpace(contract.ID) == "" {
			return errors.New("storage contract id must not be empty")
		}
		if contracts[contract.ID] {
			return fmt.Errorf("duplicate storage contract id %q", contract.ID)
		}
		if !zones[contract.Zone] {
			return fmt.Errorf("storage contract %q references undefined trust zone %q", contract.ID, contract.Zone)
		}
		contracts[contract.ID] = true
	}
	return nil
}

func ValidateDeployment(spec *DeploymentSpec) error {
	if spec == nil {
		return errors.New("deployment spec is nil")
	}
	if strings.TrimSpace(spec.SchemaVersion) == "" {
		return errors.New("deployment schema_version must not be empty")
	}
	if strings.TrimSpace(spec.Module) == "" {
		return errors.New("deployment module must not be empty")
	}
	if strings.TrimSpace(spec.GoVersion) == "" {
		return errors.New("deployment go_version must not be empty")
	}
	if spec.MaxExternalDependencies != 0 {
		return fmt.Errorf("max_external_dependencies must be 0, got %d", spec.MaxExternalDependencies)
	}
	if !spec.ForbidReplaceDirectives {
		return errors.New("forbid_replace_directives must be true")
	}
	if len(spec.BuildTargets) == 0 {
		return errors.New("build_targets must not be empty")
	}
	seenTargets := map[string]bool{}
	for _, target := range spec.BuildTargets {
		if strings.TrimSpace(target.Goos) == "" || strings.TrimSpace(target.Goarch) == "" || strings.TrimSpace(target.Entrypoint) == "" {
			return errors.New("build target must declare goos, goarch, and entrypoint")
		}
		if target.CGOEnabled {
			return fmt.Errorf("build target %s/%s must set cgo_enabled false", target.Goos, target.Goarch)
		}
		key := target.Goos + "/" + target.Goarch
		if seenTargets[key] {
			return fmt.Errorf("duplicate build target %s", key)
		}
		seenTargets[key] = true
	}
	return nil
}

func ValidateGovernance(spec *GovernanceSpec) error {
	if spec == nil {
		return errors.New("governance spec is nil")
	}
	if strings.TrimSpace(spec.SchemaVersion) == "" {
		return errors.New("governance schema_version must not be empty")
	}
	if spec.HorizonYears < 100 {
		return fmt.Errorf("horizon_years must be at least 100, got %d", spec.HorizonYears)
	}
	ruleIDs := map[string]bool{}
	testNames := map[string]bool{}
	for _, rule := range spec.Rules {
		if strings.TrimSpace(rule.ID) == "" {
			return errors.New("governance rule id must not be empty")
		}
		if strings.TrimSpace(rule.Name) == "" {
			return fmt.Errorf("governance rule %q name must not be empty", rule.ID)
		}
		if strings.TrimSpace(rule.EnforcedBy) == "" {
			return fmt.Errorf("governance rule %q enforced_by must not be empty", rule.ID)
		}
		if ruleIDs[rule.ID] {
			return fmt.Errorf("duplicate governance rule id %q", rule.ID)
		}
		ruleIDs[rule.ID] = true
		if testNames[rule.EnforcedBy] {
			return fmt.Errorf("duplicate governance test name %q", rule.EnforcedBy)
		}
		testNames[rule.EnforcedBy] = true
	}
	return nil
}
