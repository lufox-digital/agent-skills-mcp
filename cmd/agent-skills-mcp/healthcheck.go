package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// checkHealth asks the server that listens on listenAddr for /healthz. The container
// image has no shell and no HTTP client, so the binary itself is the probe.
func checkHealth(ctx context.Context, listenAddr string) error {
	target, err := healthURL(ctx, listenAddr)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return fmt.Errorf("build health request: %w", err)
	}

	// A transport of its own ignores HTTP_PROXY: the probe must reach this container only.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("query health endpoint: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint answered %s", resp.Status)
	}

	return nil
}

// healthURL turns a listen address into the URL of the health endpoint. An address
// without a specific host, such as ":8080" or "0.0.0.0:8080", is reached over loopback.
func healthURL(ctx context.Context, listenAddr string) (string, error) {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "", fmt.Errorf("invalid LISTEN_ADDR: %w", err)
	}

	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}

	// The server also accepts a service name as the port, a URL does not.
	portNumber, err := net.DefaultResolver.LookupPort(ctx, "tcp", port)
	if err != nil {
		return "", fmt.Errorf("invalid LISTEN_ADDR: %w", err)
	}

	u := url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(portNumber)), Path: "/healthz"}

	return u.String(), nil
}
