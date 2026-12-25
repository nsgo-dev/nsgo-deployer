// Package kube holds what every target on Kubernetes shares: the connection, and the checks that follow the rollout of a Deployment.
package kube

import (
	"cmp"
	"fmt"
	"os"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Config says how to reach a cluster. The fields mean what they mean in package k8s.
type Config struct {
	Context    string
	Namespace  string
	Kubeconfig string
	AllowExec  bool
	REST       *rest.Config
}

// Connect contacts nothing. It also returns the name of the context, which is empty for a caller's own connection and inside a cluster.
func Connect(cfg Config) (conn *rest.Config, context, namespace string, err error) {
	conn, namespace = cfg.REST, metav1.NamespaceDefault
	if conn != nil {
		conn = rest.CopyConfig(conn)
	} else {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		standard := cfg.Kubeconfig == "" || slices.ContainsFunc(rules.Precedence, func(p string) bool { return sameFile(p, cfg.Kubeconfig) })
		rules.ExplicitPath = cfg.Kubeconfig
		loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: cfg.Context})
		if conn, err = loader.ClientConfig(); err != nil {
			return nil, "", "", err
		}
		if namespace, _, err = loader.Namespace(); err != nil {
			return nil, "", "", err
		}
		raw, err := loader.RawConfig() // the same reading of the files as above
		if err != nil {
			return nil, "", "", err
		}
		context = cmp.Or(cfg.Context, raw.CurrentContext)
		// A helper runs as the user, so a kubeconfig from somewhere else must not start one unasked.
		if conn.ExecProvider != nil && !standard && !cfg.AllowExec {
			return nil, "", "", fmt.Errorf("kubeconfig %s gets its credentials by running the program %q; set AllowExec if you trust this file", cfg.Kubeconfig, conn.ExecProvider.Command)
		}
	}
	if cfg.Namespace != "" {
		namespace = cfg.Namespace
	}
	if conn.UserAgent == "" {
		conn.UserAgent = "nsgo-deployer"
	}
	// By default client-go prints the API server's warnings to the program's standard error.
	if conn.WarningHandler == nil && conn.WarningHandlerWithContext == nil {
		conn.WarningHandler = rest.NoWarnings{}
	}
	// client-go's default of 5 requests a second makes a plan visibly slow.
	if conn.QPS == 0 && conn.RateLimiter == nil {
		conn.QPS, conn.Burst = 50, 100
	}
	return conn, context, namespace, nil
}

func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}
