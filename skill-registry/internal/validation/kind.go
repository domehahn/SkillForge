package validation

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/skillforge/skill-registry/internal/metadata"
	"gopkg.in/yaml.v3"
)

// Artifact kind of a supply-chain package (skillspec docs/artifact-kinds.md, decision D3). The package itself says what it is: skill.yaml
// `kind: skill` (the default when absent) or `kind: hook` with the hook contract. The registry never stores a package under a kind its own
// contract contradicts:
//
//   - a package that declares a hook is published as a hook artifact (/api/v1/artifacts/hook/...) and nowhere else;
//   - a package that declares a skill (a contract file without `kind: hook`) is never published as a hook;
//   - a package whose kind cannot be read unambiguously is not published at all.
const (
	packageKindSkill = "skill"
	packageKindHook  = "hook"
)

var (
	hookEventRE    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(?:[.-][A-Za-z0-9]+)*$`)
	hookContractRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.-]*/v[1-9][0-9]*$`)
	// contractFileNames are the contract files the supply chain reads at the package root (skpm: skill.yaml; skil all of them).
	contractFileNames = []string{"skill.yaml", "skill.yml", "skil.yaml", "skil.yml", ".skil/contract.yaml"}
	knownHookMembers  = map[string]bool{"events": true, "input_contracts": true, "output_contract": true, "command": true, "timeout_seconds": true}
)

// hookContract is the `hook` member of skill.yaml (skillspec schemas/skill.schema.json).
type hookContract struct {
	Events         []string `yaml:"events"`
	InputContracts []string `yaml:"input_contracts"`
	OutputContract string   `yaml:"output_contract"`
	Command        []string `yaml:"command"`
	TimeoutSeconds int      `yaml:"timeout_seconds"`
}

// declaredPackage is what the contract files of a package say about its kind.
type declaredPackage struct {
	// Kind is skill or hook. Declared is false when the package has no contract file at all (then Kind is skill).
	Kind     string
	Declared bool
	// Hook, Name, ... are read from the contract file that declares the hook (nil/empty for a skill).
	Hook        *hookContract
	Name        string
	Namespace   string
	Version     string
	Description string
	Owners      []string
	Tags        []string
	File        string
}

// stripPackagingRoot returns the files keyed by their path below the single top-level directory all of them share, if there is one (the
// packaging root skil and skpm remove), else unchanged.
func stripPackagingRoot(files map[string][]byte) map[string][]byte {
	root := ""
	for p := range files {
		i := strings.IndexByte(p, '/')
		if i <= 0 {
			return files
		}
		if root == "" {
			root = p[:i]
		} else if root != p[:i] {
			return files
		}
	}
	if root == "" {
		return files
	}
	out := make(map[string][]byte, len(files))
	for p, c := range files {
		out[p[len(root)+1:]] = c
	}
	return out
}

func isContractFile(p string) bool {
	for _, n := range contractFileNames {
		if strings.EqualFold(p, n) {
			return true
		}
	}
	return false
}

// readDeclaredPackage reads the kind from every contract file at the package root. All of them must be readable and state the same kind.
func readDeclaredPackage(files map[string][]byte) (*declaredPackage, error) {
	rooted := stripPackagingRoot(files)
	// Contract files are looked up below the packaging root and, in case a consumer does not strip one, at the archive root as well.
	candidates := map[string][]byte{}
	for _, set := range []map[string][]byte{rooted, files} {
		for p, c := range set {
			if isContractFile(p) {
				candidates[p] = c
			}
		}
	}
	var names []string
	for p := range candidates {
		names = append(names, p)
	}
	sort.Strings(names)
	out := &declaredPackage{Kind: packageKindSkill}
	for _, name := range names {
		d, err := readContractKind(candidates[name])
		if err != nil {
			return nil, fmt.Errorf("artifact kind: %s: %w", name, err)
		}
		if out.Declared && d.Kind != out.Kind {
			return nil, fmt.Errorf("artifact kind: %s declares %s but %s declares %s", out.File, out.Kind, name, d.Kind)
		}
		if !out.Declared {
			d.File, d.Declared = name, true
			out = d
		}
	}
	if out.Kind == packageKindHook {
		if err := validateHookContract(out.Hook, rooted); err != nil {
			return nil, fmt.Errorf("artifact kind: %s: %w", out.File, err)
		}
	}
	return out, nil
}

// readContractKind never guesses: unreadable YAML, a repeated member (a decoder error), a second document, a top level that is not a mapping,
// a `kind` that is not exactly skill or hook, `hook` without `kind: hook` or the reverse, and unknown members of `hook` are errors.
func readContractKind(data []byte) (*declaredPackage, error) {
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("unreadable contract: %w", err)
	}
	var second yaml.Node
	if err := dec.Decode(&second); err == nil {
		return nil, errors.New("the contract holds more than one YAML document")
	}
	var root map[string]yaml.Node
	if err := doc.Decode(&root); err != nil {
		return nil, fmt.Errorf("the contract is not a mapping: %w", err)
	}
	out := &declaredPackage{Kind: packageKindSkill}
	if node, ok := root["kind"]; ok {
		if node.Kind != yaml.ScalarNode || (node.Tag != "!!str" && node.Tag != "") {
			return nil, errors.New("kind must be a plain string")
		}
		if node.Value != packageKindSkill && node.Value != packageKindHook {
			return nil, fmt.Errorf("unknown kind %q (want skill or hook)", node.Value)
		}
		out.Kind = node.Value
	}
	hookNode, hasHook := root["hook"]
	switch {
	case out.Kind == packageKindHook && !hasHook:
		return nil, errors.New("kind hook requires the hook contract")
	case out.Kind != packageKindHook && hasHook:
		return nil, errors.New("hook contract present but kind is not hook")
	case !hasHook:
		return out, nil
	}
	var members map[string]yaml.Node
	if err := hookNode.Decode(&members); err != nil {
		return nil, fmt.Errorf("hook must be a mapping: %w", err)
	}
	for k := range members {
		if !knownHookMembers[k] {
			return nil, fmt.Errorf("unknown member %q in hook", k)
		}
	}
	var h hookContract
	if err := hookNode.Decode(&h); err != nil {
		return nil, fmt.Errorf("hook: %w", err)
	}
	out.Hook = &h
	// Identity for a manifest derived from the contract. A native skil contract carries it below `skill`.
	if _, native := root["skill"]; native {
		var nat struct {
			Skill struct {
				Name        string `yaml:"name"`
				Version     string `yaml:"version"`
				Description string `yaml:"description"`
			} `yaml:"skill"`
		}
		if err := doc.Decode(&nat); err != nil {
			return nil, fmt.Errorf("contract identity: %w", err)
		}
		out.Name, out.Version, out.Description = nat.Skill.Name, nat.Skill.Version, nat.Skill.Description
		return out, nil
	}
	var ident struct {
		Name        string   `yaml:"name"`
		Namespace   string   `yaml:"namespace"`
		Version     string   `yaml:"version"`
		Description string   `yaml:"description"`
		Owners      []string `yaml:"owners"`
		Tags        []string `yaml:"tags"`
	}
	if err := doc.Decode(&ident); err != nil {
		return nil, fmt.Errorf("contract identity: %w", err)
	}
	out.Name, out.Namespace, out.Version, out.Description, out.Owners, out.Tags = ident.Name, ident.Namespace, ident.Version, ident.Description, ident.Owners, ident.Tags
	return out, nil
}

func validateHookContract(h *hookContract, rooted map[string][]byte) error {
	if h == nil {
		return errors.New("kind hook requires the hook contract")
	}
	list := func(what string, values []string, re *regexp.Regexp, maxLen int) error {
		if len(values) == 0 || len(values) > 32 {
			return fmt.Errorf("hook.%s must have 1..32 entries", what)
		}
		seen := map[string]bool{}
		for _, v := range values {
			if len(v) > maxLen || !re.MatchString(v) {
				return fmt.Errorf("hook.%s entry %q is malformed", what, v)
			}
			if seen[v] {
				return fmt.Errorf("hook.%s lists %q twice", what, v)
			}
			seen[v] = true
		}
		return nil
	}
	if err := list("events", h.Events, hookEventRE, 64); err != nil {
		return err
	}
	if err := list("input_contracts", h.InputContracts, hookContractRE, 96); err != nil {
		return err
	}
	if len(h.OutputContract) > 96 || !hookContractRE.MatchString(h.OutputContract) {
		return fmt.Errorf("hook.output_contract %q must be <Name>/v<N>", h.OutputContract)
	}
	if len(h.Command) == 0 || len(h.Command) > 32 {
		return errors.New("hook.command must have 1..32 entries")
	}
	for _, a := range h.Command {
		if a == "" || len(a) > 256 || strings.ContainsRune(a, 0) {
			return errors.New("hook.command entries must be non-empty strings of at most 256 bytes")
		}
	}
	exe := h.Command[0]
	if strings.ContainsAny(exe, "\\\x00") || strings.HasPrefix(exe, "/") || (len(exe) > 1 && exe[1] == ':') || path.Clean(exe) != exe || exe == "." || exe == ".." || strings.HasPrefix(exe, "../") {
		return fmt.Errorf("hook.command[0] %q must be a clean relative path inside the package", exe)
	}
	if _, ok := rooted[exe]; !ok {
		return fmt.Errorf("hook.command[0] %q is not a file of the package", exe)
	}
	if h.TimeoutSeconds < 1 || h.TimeoutSeconds > 3600 {
		return errors.New("hook.timeout_seconds must be within 1..3600")
	}
	return nil
}

// checkRouteKind enforces the three rules at the top of this file for a publish to the artifact kind routeKind.
func checkRouteKind(d *declaredPackage, routeKind string) error {
	switch {
	case d.Kind == packageKindHook && routeKind != metadata.ArtifactKindHook:
		return fmt.Errorf("the package declares kind hook (%s): it is published as a hook artifact and never as %s", d.File, routeKind)
	case routeKind == metadata.ArtifactKindHook && d.Declared && d.Kind != packageKindHook:
		return fmt.Errorf("the package declares kind %s (%s): a skill package is never published as a hook", d.Kind, d.File)
	}
	return nil
}

// bindHookSpec makes the registry manifest and the package contract one statement. Without artifact.yaml the hook spec is derived from the
// contract; with one, every member both state must agree, and the contract fills what artifact.yaml leaves out.
func bindHookSpec(m *metadata.ArtifactManifest, d *declaredPackage) error {
	if d.Kind != packageKindHook || d.Hook == nil {
		return nil
	}
	if m.Spec.Hook == nil {
		m.Spec.Hook = &metadata.HookSpec{}
	}
	s, h := m.Spec.Hook, d.Hook
	if len(s.Command) > 0 && !equalStrings(s.Command, h.Command) {
		return fmt.Errorf("spec.hook.command differs from hook.command of %s", d.File)
	}
	if s.Image != "" {
		return fmt.Errorf("spec.hook.image is set but %s declares a packaged hook command", d.File)
	}
	if s.TimeoutSeconds != 0 && s.TimeoutSeconds != h.TimeoutSeconds {
		return fmt.Errorf("spec.hook.timeout_seconds differs from hook.timeout_seconds of %s", d.File)
	}
	if len(s.Events) > 0 && !equalStrings(s.Events, h.Events) {
		return fmt.Errorf("spec.hook.events differs from hook.events of %s", d.File)
	}
	if len(s.InputContracts) > 0 && !equalStrings(s.InputContracts, h.InputContracts) {
		return fmt.Errorf("spec.hook.input_contracts differs from hook.input_contracts of %s", d.File)
	}
	if s.OutputContract != "" && s.OutputContract != h.OutputContract {
		return fmt.Errorf("spec.hook.output_contract differs from hook.output_contract of %s", d.File)
	}
	s.Command, s.TimeoutSeconds = append([]string(nil), h.Command...), h.TimeoutSeconds
	s.Events, s.InputContracts, s.OutputContract = append([]string(nil), h.Events...), append([]string(nil), h.InputContracts...), h.OutputContract
	return nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
