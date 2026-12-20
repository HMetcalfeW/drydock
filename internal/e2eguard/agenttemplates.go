package e2eguard

import (
	"encoding/json"
	"fmt"
	"sort"
)

const (
	helmReleaseNameAnnotation      = "meta.helm.sh/release-name"
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"
)

// UnownedAgentTemplatesIn parses `kubectl get agenttemplates.api.kagent.dev --all-namespaces -o json` and
// returns "namespace/name" for every AgentTemplate that the Helm release named release, installed in
// releaseNamespace, does not own. The release is the only place a drydock agent definition may come from;
// the kagent examples are installed by kagent's own release, so one of them is listed here. Ownership is
// the pair of annotations Helm records at install: a guard against a stray install, not against a user who
// writes the annotations by hand. An empty list is a clean cluster.
func UnownedAgentTemplatesIn(data []byte, release, releaseNamespace string) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Namespace   string            `json:"namespace"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parse the AgentTemplate list: %w", err)
	}
	var unowned []string
	for _, it := range list.Items {
		a := it.Metadata.Annotations
		if a[helmReleaseNameAnnotation] == release && a[helmReleaseNamespaceAnnotation] == releaseNamespace {
			continue
		}
		unowned = append(unowned, it.Metadata.Namespace+"/"+it.Metadata.Name)
	}
	sort.Strings(unowned)
	return unowned, nil
}
