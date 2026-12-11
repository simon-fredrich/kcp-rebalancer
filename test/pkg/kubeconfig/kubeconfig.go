package kubeconfig

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// GenerateRootShardConfig generates a root shard kubeconfig using cert-manager certificates.
// It retrieves the client certificate and key from a Kubernetes Secret and assembles a kubeconfig.
func GenerateRootShardConfig(ctx context.Context, kubeconfig, namespace, serverURL, outputPath string) error {
	// Load the kubeconfig
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return fmt.Errorf("failed to build kubernetes config: %w", err)
	}

	// Create a clientset
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create clientset: %w", err)
	}

	certName := "kcp-apibinding-lifecycle-admin"
	secretName := "kcp-apibinding-lifecycle-admin"

	// Wait for the secret to be created (cert-manager will populate it)
	err = wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		secret, err := clientset.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}

		// Check if both certificate and key are present
		_, hasCert := secret.Data[corev1.TLSCertKey]
		_, hasKey := secret.Data[corev1.TLSPrivateKeyKey]
		if !hasCert || !hasKey {
			return false, nil
		}

		return true, nil
	})
	if err != nil {
		return fmt.Errorf("certificate secret not ready: %w", err)
	}

	// Get the secret containing the certificate and key
	secret, err := clientset.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get secret: %w", err)
	}

	clientCertData, ok := secret.Data[corev1.TLSCertKey]
	if !ok {
		return fmt.Errorf("secret missing %s", corev1.TLSCertKey)
	}

	clientKeyData, ok := secret.Data[corev1.TLSPrivateKeyKey]
	if !ok {
		return fmt.Errorf("secret missing %s", corev1.TLSPrivateKeyKey)
	}

	// Verify the certificate has system:masters privileges
	block, _ := pem.Decode(clientCertData)
	if block == nil {
		return fmt.Errorf("failed to parse certificate PEM")
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("failed to parse certificate: %w", err)
	}

	// Check for system:masters in organization
	hasSystemMasters := false
	for _, org := range cert.Subject.Organization {
		if org == "system:masters" {
			hasSystemMasters = true
			break
		}
	}
	if !hasSystemMasters {
		return fmt.Errorf("certificate lacks system:masters admin privileges, subject: %s", cert.Subject.String())
	}

	// Ensure the certificate is not expired
	if time.Now().After(cert.NotAfter) {
		return fmt.Errorf("certificate has expired: %v", cert.NotAfter)
	}

	// Ensure the server URL includes the /clusters/root path
	if !strings.Contains(serverURL, "/clusters/") {
		serverURL = strings.TrimRight(serverURL, "/") + "/clusters/root"
	}

	// Build the kubeconfig
	configAPI := &clientcmdapi.Config{
		Kind:       "Config",
		APIVersion: "v1",
		Clusters: map[string]*clientcmdapi.Cluster{
			"kcp": {
				Server:                serverURL,
				InsecureSkipTLSVerify: true,
			},
		},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			certName: {
				ClientCertificateData: clientCertData,
				ClientKeyData:         clientKeyData,
			},
		},
		Contexts: map[string]*clientcmdapi.Context{
			certName: {
				Cluster:  "kcp",
				AuthInfo: certName,
			},
		},
		CurrentContext: certName,
	}

	// Write the kubeconfig
	if err := clientcmd.WriteToFile(*configAPI, outputPath); err != nil {
		return fmt.Errorf("failed to write kubeconfig: %w", err)
	}

	// Set restrictive permissions
	if err := os.Chmod(outputPath, 0600); err != nil {
		return fmt.Errorf("failed to set kubeconfig permissions: %w", err)
	}

	return nil
}

// GenerateRootShardConfigInTemp generates a root shard kubeconfig in a temporary file.
// Returns the path to the generated kubeconfig.
func GenerateRootShardConfigInTemp(ctx context.Context, kubeconfig, namespace, serverURL string) (string, error) {
	tempDir, err := os.MkdirTemp("", "kcp-kubeconfig-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp directory: %w", err)
	}

	outputPath := filepath.Join(tempDir, "root-shard-kubeconfig")
	if err := GenerateRootShardConfig(ctx, kubeconfig, namespace, serverURL, outputPath); err != nil {
		os.RemoveAll(tempDir)
		return "", err
	}

	return outputPath, nil
}

