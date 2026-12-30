/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command check-helm-sync verifies that the Helm chart's CRD schema and RBAC
// rules stay in sync with the generated manifests under config/.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	configCRDPath         = "config/crd/bases/myapp.example.com_webapps.yaml"
	configManagerRolePath = "config/rbac/role.yaml"
	configMetricsAuthPath = "config/rbac/metrics_auth_role.yaml"
	chartPath             = "chart/webapp-operator"
	releaseName           = "sync-check"
	releaseNamespace      = "webapp-operator-system"
	kindClusterRole       = "ClusterRole"
	kindServiceAccount    = "ServiceAccount"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "helm sync check failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("OK: Helm chart CRD and RBAC manifests match config/.")
}

func run() error {
	rendered, err := renderHelmChart()
	if err != nil {
		return err
	}

	docs, err := decodeYAMLStream(rendered)
	if err != nil {
		return fmt.Errorf("decode rendered Helm manifests: %w", err)
	}

	if err := checkCRD(docs); err != nil {
		return err
	}
	if err := checkRBAC(docs); err != nil {
		return err
	}
	return nil
}

func renderHelmChart() ([]byte, error) {
	cmd := exec.Command("helm", "template", releaseName, chartPath, "--namespace", releaseNamespace)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("helm template failed: %w\n%s", err, string(out))
	}
	return out, nil
}

func decodeYAMLStream(data []byte) ([]map[string]any, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var docs []map[string]any
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(doc) == 0 {
			continue
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

func decodeSingleYAML(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	docs, err := decodeYAMLStream(raw)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if len(docs) != 1 {
		return nil, fmt.Errorf("expected 1 YAML document in %s, got %d", path, len(docs))
	}
	return docs[0], nil
}

func checkCRD(docs []map[string]any) error {
	expectedDoc, err := decodeSingleYAML(configCRDPath)
	if err != nil {
		return err
	}

	var helmCRD map[string]any
	for _, d := range docs {
		if d["kind"] == "CustomResourceDefinition" && metadataName(d) == "webapps.myapp.example.com" {
			helmCRD = d
			break
		}
	}
	if helmCRD == nil {
		return errors.New("rendered Helm chart is missing CustomResourceDefinition webapps.myapp.example.com")
	}

	expectedSpec, ok := expectedDoc["spec"].(map[string]any)
	if !ok {
		return fmt.Errorf("%s has no spec map", configCRDPath)
	}
	helmSpec, ok := helmCRD["spec"].(map[string]any)
	if !ok {
		return errors.New("rendered Helm CRD has no spec map")
	}

	// Copy and strip Helm-templated conversion block before comparing schemas.
	helmSpecCopy := make(map[string]any, len(helmSpec))
	for k, v := range helmSpec {
		if k == "conversion" {
			continue
		}
		helmSpecCopy[k] = v
	}

	if !reflect.DeepEqual(expectedSpec, helmSpecCopy) {
		return fmt.Errorf(
			"helm CRD spec (chart/webapp-operator/templates/crd.yaml) drifted from %s",
			configCRDPath,
		)
	}
	return nil
}

func checkRBAC(docs []map[string]any) error {
	expectedManager, err := decodeClusterRole(configManagerRolePath)
	if err != nil {
		return err
	}
	expectedMetricsAuth, err := decodeClusterRole(configMetricsAuthPath)
	if err != nil {
		return err
	}

	var helmManager *rbacv1.ClusterRole
	var helmMetricsAuth *rbacv1.ClusterRole
	var metricsAuthBinding *rbacv1.ClusterRoleBinding
	var managerSA string

	for _, d := range docs {
		kind, _ := d["kind"].(string)
		name := metadataName(d)
		switch {
		case kind == kindServiceAccount:
			managerSA = name
		case kind == kindClusterRole && strings.HasSuffix(name, "-manager"):
			cr, err := toClusterRole(d)
			if err != nil {
				return err
			}
			helmManager = cr
		case kind == kindClusterRole && strings.HasSuffix(name, "-metrics-auth"):
			cr, err := toClusterRole(d)
			if err != nil {
				return err
			}
			helmMetricsAuth = cr
		case kind == "ClusterRoleBinding" && strings.HasSuffix(name, "-metrics-auth"):
			crb, err := toClusterRoleBinding(d)
			if err != nil {
				return err
			}
			metricsAuthBinding = crb
		}
	}

	if helmManager == nil {
		return errors.New("rendered Helm chart is missing *-manager ClusterRole")
	}
	if err := comparePolicyRules("manager-role", expectedManager.Rules, helmManager.Rules); err != nil {
		return err
	}

	if helmMetricsAuth == nil {
		return errors.New("rendered Helm chart is missing *-metrics-auth ClusterRole")
	}
	if err := comparePolicyRules("metrics-auth-role", expectedMetricsAuth.Rules, helmMetricsAuth.Rules); err != nil {
		return err
	}

	if metricsAuthBinding == nil {
		return errors.New("rendered Helm chart is missing *-metrics-auth ClusterRoleBinding")
	}
	if metricsAuthBinding.RoleRef.Kind != kindClusterRole ||
		metricsAuthBinding.RoleRef.Name != helmMetricsAuth.Name {
		return fmt.Errorf(
			"metrics-auth ClusterRoleBinding roleRef (%s/%s) does not target %s",
			metricsAuthBinding.RoleRef.Kind, metricsAuthBinding.RoleRef.Name, helmMetricsAuth.Name,
		)
	}
	bound := false
	for _, s := range metricsAuthBinding.Subjects {
		if s.Kind == kindServiceAccount && s.Name == managerSA && s.Namespace == releaseNamespace {
			bound = true
			break
		}
	}
	if !bound {
		return fmt.Errorf(
			"metrics-auth ClusterRoleBinding does not bind ServiceAccount %s/%s",
			releaseNamespace, managerSA,
		)
	}
	return nil
}

func decodeClusterRole(path string) (*rbacv1.ClusterRole, error) {
	doc, err := decodeSingleYAML(path)
	if err != nil {
		return nil, err
	}
	return toClusterRole(doc)
}

func toClusterRole(doc map[string]any) (*rbacv1.ClusterRole, error) {
	b, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var cr rbacv1.ClusterRole
	if err := json.Unmarshal(b, &cr); err != nil {
		return nil, err
	}
	return &cr, nil
}

func toClusterRoleBinding(doc map[string]any) (*rbacv1.ClusterRoleBinding, error) {
	b, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var crb rbacv1.ClusterRoleBinding
	if err := json.Unmarshal(b, &crb); err != nil {
		return nil, err
	}
	return &crb, nil
}

func metadataName(doc map[string]any) string {
	meta, _ := doc["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	return name
}

func normalizeRules(rules []rbacv1.PolicyRule) []string {
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		groups := slices.Clone(r.APIGroups)
		resources := slices.Clone(r.Resources)
		verbs := slices.Clone(r.Verbs)
		nonRes := slices.Clone(r.NonResourceURLs)
		names := slices.Clone(r.ResourceNames)
		slices.Sort(groups)
		slices.Sort(resources)
		slices.Sort(verbs)
		slices.Sort(nonRes)
		slices.Sort(names)
		out = append(out, fmt.Sprintf("groups=%v resources=%v names=%v nonResource=%v verbs=%v",
			groups, resources, names, nonRes, verbs))
	}
	slices.Sort(out)
	return out
}

func comparePolicyRules(label string, expected, actual []rbacv1.PolicyRule) error {
	expNorm := normalizeRules(expected)
	actNorm := normalizeRules(actual)
	if !reflect.DeepEqual(expNorm, actNorm) {
		return fmt.Errorf(
			"helm RBAC %s drifted from config/rbac:\nexpected:\n  %s\nactual:\n  %s",
			label, strings.Join(expNorm, "\n  "), strings.Join(actNorm, "\n  "),
		)
	}
	return nil
}
