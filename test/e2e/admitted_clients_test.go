//go:build e2e

package e2e

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A NetworkPolicy does not cut a connection that is already open, and the chart is installed after the clients of
// the database and of the agentgateway controller have connected. These tests open a new connection from inside
// each admitted pod, with an ephemeral container, which shares the pod's address and labels.

const (
	databaseSelector = "app.kubernetes.io/name=kagent,app.kubernetes.io/component=database"
	nsSubstrate      = "ate-system"

	// connectScript opens a new TCP connection to "$1":"$2", with two retries.
	connectScript = `for attempt in 1 2 3; do
  if timeout 5 bash -c 'exec 3<>/dev/tcp/"$1"/"$2"' _ "$1" "$2"; then
    echo "connected on attempt $attempt"
    exit 0
  fi
  sleep 2
done
exit 1`

	// ephemeralProfile gives an ephemeral container a user: the restricted profile refuses root and the database
	// image names no other. 65532 is also the snapshot store's user, which runInStorePod relies on.
	ephemeralProfile = `{"securityContext":{"runAsUser":65532,"runAsGroup":65532}}`
)

// substrateDatabaseSecrets hold Substrate's connection strings to the database.
var substrateDatabaseSecrets = []string{"substrate-postgres-readwrite", "substrate-postgres-owner"}

// databaseImage is the image of the live database pod, which has bash and is already on a node.
func databaseImage(t testing.TB) string {
	t.Helper()
	image := runningPods(t, nsKagent, databaseSelector)[0].Spec.Containers[0].Image
	require.NotEmpty(t, image)
	return image
}

// serviceIP is the cluster address of a Service, which must have one.
func serviceIP(t testing.TB, namespace, service string) string {
	t.Helper()
	ip := jsonValue(t, namespace, service, "{.spec.clusterIP}")
	require.NotNil(t, net.ParseIP(ip), "%s in %s has no cluster address: %q", service, namespace, ip)
	return ip
}

// runEphemeral adds to the pod an ephemeral container, named after purpose, that runs command as uid and gid
// 65532, waits until it ends and returns its exit code and what kubectl logs reads of it. The container cannot
// be removed; it stays, ended, until the pod goes, so each has a name of its own.
func runEphemeral(t *testing.T, namespace, pod, image, purpose string, command ...string) (code int, logs cmdResult) {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "profile.json")
	require.NoError(t, os.WriteFile(profile, []byte(ephemeralProfile), 0o600))
	container := "drydock-e2e-" + purpose + "-" + randHex(t, 4)
	kubectl(t, append([]string{
		"-n", namespace, "debug", "pod/" + pod, "--quiet", "--container=" + container, "--image=" + image,
		"--image-pull-policy=IfNotPresent", "--profile=restricted", "--custom=" + profile, "--",
	}, command...)...)

	eventually(t, 3*time.Minute, 2*time.Second, "the container "+container+" in "+namespace+"/"+pod+" ends", func() (bool, string) {
		res := run(t, time.Minute, "kubectl", "-n", namespace, "get", "pod/"+pod, "-o", "json")
		if res.code != 0 {
			return false, res.combined()
		}
		exit, state, err := ephemeralExit([]byte(res.stdout), container)
		if err != nil || exit == nil {
			return false, state
		}
		code = *exit
		return true, ""
	})
	return code, run(t, time.Minute, "kubectl", "-n", namespace, "logs", "pod/"+pod, "-c", container)
}

// assertNewConnection adds an ephemeral container to the pod and requires that it connects to host:port.
func assertNewConnection(t *testing.T, namespace, pod, image, host string, port int) {
	t.Helper()
	code, logs := runEphemeral(t, namespace, pod, image, "connect",
		"bash", "-c", connectScript, "_", host, strconv.Itoa(port))
	assert.Zero(t, code, "a new connection from %s/%s to %s:%d must succeed\n%s", namespace, pod, host, port, logs.combined())
}

// ephemeralExit reads the named ephemeral container's state from a pod: its exit code once it has ended, and
// its state as text.
func ephemeralExit(pod []byte, container string) (exit *int, state string, err error) {
	var p struct {
		Status struct {
			EphemeralContainerStatuses []struct {
				Name  string          `json:"name"`
				State json.RawMessage `json:"state"`
			} `json:"ephemeralContainerStatuses"`
		} `json:"status"`
	}
	if err := json.Unmarshal(pod, &p); err != nil {
		return nil, err.Error(), err
	}
	for _, c := range p.Status.EphemeralContainerStatuses {
		if c.Name != container {
			continue
		}
		var s struct {
			Terminated *struct {
				ExitCode int `json:"exitCode"`
			} `json:"terminated"`
		}
		if err := json.Unmarshal(c.State, &s); err != nil {
			return nil, err.Error(), err
		}
		if s.Terminated == nil {
			return nil, string(c.State), nil
		}
		return &s.Terminated.ExitCode, string(c.State), nil
	}
	return nil, "no status yet", nil
}

type secretName struct {
	Name string `json:"name"`
}

type secretRefContainer struct {
	Env []struct {
		ValueFrom struct {
			SecretKeyRef secretName `json:"secretKeyRef"`
		} `json:"valueFrom"`
	} `json:"env"`
	EnvFrom []struct {
		SecretRef secretName `json:"secretRef"`
	} `json:"envFrom"`
}

// secretClients names the Running pods of a pod list that take one of secrets, by volume or by environment.
func secretClients(list []byte, secrets []string) ([]string, error) {
	var pods struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				Volumes []struct {
					Secret struct {
						SecretName string `json:"secretName"`
					} `json:"secret"`
					Projected struct {
						Sources []struct {
							Secret secretName `json:"secret"`
						} `json:"sources"`
					} `json:"projected"`
				} `json:"volumes"`
				InitContainers []secretRefContainer `json:"initContainers"`
				Containers     []secretRefContainer `json:"containers"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(list, &pods); err != nil {
		return nil, err
	}
	var clients []string
	for _, pod := range pods.Items {
		if pod.Status.Phase != "Running" || pod.Metadata.DeletionTimestamp != "" {
			continue
		}
		var used []string
		for _, v := range pod.Spec.Volumes {
			used = append(used, v.Secret.SecretName)
			for _, s := range v.Projected.Sources {
				used = append(used, s.Secret.Name)
			}
		}
		for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
			for _, e := range c.Env {
				used = append(used, e.ValueFrom.SecretKeyRef.Name)
			}
			for _, e := range c.EnvFrom {
				used = append(used, e.SecretRef.Name)
			}
		}
		if slices.ContainsFunc(used, func(name string) bool { return slices.Contains(secrets, name) }) {
			clients = append(clients, pod.Metadata.Name)
		}
	}
	return clients, nil
}

// TestDatabaseAdmitsItsClients checks that a new connection to the database succeeds from the kagent controller
// and from every Substrate pod that takes one of its connection strings.
func TestDatabaseAdmitsItsClients(t *testing.T) {
	failDiag(t)
	image := databaseImage(t)
	host := serviceIP(t, nsKagent, "svc/kagent-postgresql")

	for _, pod := range runningPods(t, nsKagent, controllerSelector) {
		t.Run(nsKagent+"/"+pod.Metadata.Name, func(t *testing.T) {
			assertNewConnection(t, nsKagent, pod.Metadata.Name, image, host, 5432)
		})
	}
	substrate, err := secretClients([]byte(kubectl(t, "-n", nsSubstrate, "get", "pods", "-o", "json")),
		substrateDatabaseSecrets)
	require.NoError(t, err)
	require.NotEmpty(t, substrate, "no Running pod in %s takes a database Secret", nsSubstrate)
	for _, pod := range substrate {
		t.Run(nsSubstrate+"/"+pod, func(t *testing.T) {
			assertNewConnection(t, nsSubstrate, pod, image, host, 5432)
		})
	}
}

// TestGatewayControllerAdmitsItsGateways checks that a new connection to the agentgateway controller's
// configuration port succeeds from each gateway's proxy pods.
func TestGatewayControllerAdmitsItsGateways(t *testing.T) {
	failDiag(t)
	image := databaseImage(t)
	host := serviceIP(t, nsAgentgateway, "svc/agentgateway")

	for _, gw := range []struct{ namespace, name string }{
		{nsInference, "inference-gateway"},
		{nsKagent, "orchestration"},
	} {
		t.Run(gw.name, func(t *testing.T) {
			if gw.name == "orchestration" {
				requireOrchestrationGateway(t)
			}
			for _, pod := range runningPods(t, gw.namespace, "gateway.networking.k8s.io/gateway-name="+gw.name) {
				assertNewConnection(t, gw.namespace, pod.Metadata.Name, image, host, 9978)
			}
		})
	}
}

func TestSecretClients(t *testing.T) {
	pod := func(name, phase, spec string) string {
		return `{"metadata":{"name":"` + name + `"},"status":{"phase":"` + phase + `"},"spec":` + spec + `}`
	}
	volume := `{"volumes":[{"secret":{"secretName":"wanted"}}]}`
	list := `{"items":[` +
		pod("volume", "Running", volume) + "," +
		pod("projected", "Running", `{"volumes":[{"projected":{"sources":[{"secret":{"name":"wanted"}}]}}]}`) + "," +
		pod("env", "Running", `{"containers":[{"env":[{"valueFrom":{"secretKeyRef":{"name":"wanted"}}}]}]}`) + "," +
		pod("env-from", "Running", `{"initContainers":[{"envFrom":[{"secretRef":{"name":"wanted"}}]}]}`) + "," +
		pod("other-secret", "Running", `{"volumes":[{"secret":{"secretName":"other"}}]}`) + "," +
		pod("no-secret", "Running", `{"containers":[{}]}`) + "," +
		pod("ended", "Succeeded", volume) + `]}`

	got, err := secretClients([]byte(list), []string{"wanted"})
	require.NoError(t, err)
	assert.Equal(t, []string{"volume", "projected", "env", "env-from"}, got)

	_, err = secretClients([]byte("not JSON"), []string{"wanted"})
	assert.Error(t, err)
}

func TestEphemeralExit(t *testing.T) {
	pod := func(state string) []byte {
		return []byte(`{"status":{"ephemeralContainerStatuses":[{"name":"c","state":` + state + `}]}}`)
	}
	exit, _, err := ephemeralExit(pod(`{"terminated":{"exitCode":1}}`), "c")
	require.NoError(t, err)
	require.NotNil(t, exit)
	assert.Equal(t, 1, *exit)

	for name, in := range map[string][]byte{
		"still waiting":     pod(`{"waiting":{"reason":"ContainerCreating"}}`),
		"another container": []byte(`{"status":{"ephemeralContainerStatuses":[{"name":"d","state":{}}]}}`),
		"no status":         []byte(`{"status":{}}`),
	} {
		exit, _, err := ephemeralExit(in, "c")
		require.NoError(t, err, name)
		assert.Nil(t, exit, name)
	}
}
