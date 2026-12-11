package portforward

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Manager handles kubectl port-forwards for shards.
type Manager struct {
	forwards []*exec.Cmd
	ports    []int
}

// Forward starts port-forwards for all discovered shard services.
// Returns a mapping of shard names to their URLs (e.g., "root" -> "https://127.0.0.1:8443").
// The caller is responsible for calling manager.Stop() to clean up.
func Forward(kubeconfig string, namespace string, startPort int) (*Manager, map[string]string, error) {
	// Set KUBECONFIG for all kubectl commands
	oldKubeconfig := os.Getenv("KUBECONFIG")
	os.Setenv("KUBECONFIG", kubeconfig)
	defer func() {
		if oldKubeconfig == "" {
			os.Unsetenv("KUBECONFIG")
		} else {
			os.Setenv("KUBECONFIG", oldKubeconfig)
		}
	}()

	// Get list of shard services
	cmd := exec.Command(
		"kubectl",
		"-n", namespace,
		"get", "svc", "-l", "app.kubernetes.io/name=kcp",
		"-o", "jsonpath={range .items[?(@.spec.ports[0].port==6443)]}{.metadata.name}{\"\\n\"}{end}",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to discover shard services: %w", err)
	}

	allServices := strings.Fields(string(output))
	var services []string
	for _, svc := range allServices {
		// Include root-kcp and services with "shard" in the name
		if svc == "root-kcp" || strings.Contains(svc, "shard") {
			services = append(services, svc)
		}
	}

	if len(services) == 0 {
		return nil, nil, fmt.Errorf("no shard services found")
	}

	manager := &Manager{
		forwards: make([]*exec.Cmd, len(services)),
		ports:    make([]int, len(services)),
	}
	shardOverrides := make(map[string]string)

	for i, service := range services {
		port := startPort + i
		manager.ports[i] = port

		portForwardCmd := exec.Command(
			"kubectl",
			"-n", namespace,
			"port-forward",
			"--address", "127.0.0.1",
			fmt.Sprintf("svc/%s", service),
			fmt.Sprintf("%d:6443", port),
		)
		if err := portForwardCmd.Start(); err != nil {
			manager.Stop()
			return nil, nil, fmt.Errorf("failed to start port-forward for %s: %w", service, err)
		}
		manager.forwards[i] = portForwardCmd

		// Determine shard name and add override
		var shardName string
		if service == "root-kcp" {
			shardName = "root"
		} else {
			// Extract shard name from service name (e.g., "shard-01-shard-kcp" -> "shard-01")
			shardName = strings.TrimSuffix(service, "-shard-kcp")
		}

		shardOverrides[shardName] = fmt.Sprintf("https://127.0.0.1:%d", port)
	}

	return manager, shardOverrides, nil
}

// Stop terminates all port-forward processes.
func (m *Manager) Stop() error {
	var errs []string
	for _, cmd := range m.forwards {
		if cmd.Process != nil {
			if err := cmd.Process.Kill(); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to stop some port-forwards: %s", strings.Join(errs, "; "))
	}
	return nil
}

// RootPort returns the localhost port for the root shard.
func (m *Manager) RootPort() int {
	if len(m.ports) == 0 {
		return 0
	}
	return m.ports[0]
}
