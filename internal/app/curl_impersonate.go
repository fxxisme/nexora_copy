package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	http "github.com/bogdanfinn/fhttp"
)

type upstreamHTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

type curlImpersonateClient struct {
	binGetter func() (string, error)
	proxyURL  string
}

type curlStartupError struct{ cause error }

func (e *curlStartupError) Error() string { return e.cause.Error() }
func (e *curlStartupError) Unwrap() error { return e.cause }

func newCurlImpersonateClient(proxyURL string, binGetter func() (string, error)) (*curlImpersonateClient, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	// curl's socks5:// resolves destination names locally, unlike the Go
	// SOCKS dialer. Send hostnames through the same proxy to avoid local DNS
	// poisoning or fake-IP addresses reaching the residential gateway.
	if parsed, err := url.Parse(proxyURL); err == nil && (parsed.Scheme == "socks5" || parsed.Scheme == "socks") {
		parsed.Scheme = "socks5h"
		proxyURL = parsed.String()
	}
	return &curlImpersonateClient{binGetter: binGetter, proxyURL: proxyURL}, nil
}

func (c *curlImpersonateClient) Do(req *http.Request) (*http.Response, error) {
	bin, err := c.binGetter()
	if err != nil {
		return nil, &curlStartupError{cause: err}
	}
	bodyBytes, err := readRequestBody(req)
	if err != nil {
		return nil, err
	}
	// Authenticated GETs have no payload. Pass their headers on stdin, not in
	// process arguments, and ignore curlrc options such as --location.
	headersOnStdin := req.Method == http.MethodGet && len(bodyBytes) == 0 && req.Header.Get("Authorization") != ""
	var headerInput bytes.Buffer
	args := []string{
		"--silent",
		"--show-error",
		"--no-progress-meter",
		"--max-time", strconv.Itoa(upstreamRequestSeconds),
		"--compressed",
		"--http2",
		"--suppress-connect-headers",
		"--dump-header", "-",
		"--request", req.Method,
	}
	if headersOnStdin {
		args = append([]string{"--disable", "--header", "@-"}, args...)
	}
	if c.proxyURL != "" {
		args = append(args, "--proxy", c.proxyURL)
	}
	for key, values := range req.Header {
		if strings.EqualFold(key, http.HeaderOrderKey) {
			continue
		}
		for _, value := range values {
			if value == "" {
				continue
			}
			if headersOnStdin {
				if strings.ContainsAny(key, "\r\n\x00") || strings.ContainsAny(value, "\r\n\x00") {
					return nil, errors.New("invalid upstream request header")
				}
				fmt.Fprintf(&headerInput, "%s: %s\n", key, value)
				continue
			}
			args = append(args, "--header", key+": "+value)
		}
	}
	if headersOnStdin {
		bodyBytes = headerInput.Bytes()
	} else if len(bodyBytes) > 0 || req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch {
		args = append(args, "--data-binary", "@-")
	}
	args = append(args, req.URL.String())

	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, &curlStartupError{cause: err}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &curlStartupError{cause: err}
	}
	if err := cmd.Start(); err != nil {
		return nil, &curlStartupError{cause: err}
	}
	go func() {
		defer stdin.Close()
		if len(bodyBytes) > 0 {
			_, _ = stdin.Write(bodyBytes)
		}
	}()

	reader := bufio.NewReader(stdout)
	statusCode, statusText, header, err := readCurlResponseHeader(reader)
	if err != nil {
		// On EOF curl is finishing. Wait for stderr before diagnosing CONNECT
		// failures; killing it here can discard its actual rejection reason.
		if !errors.Is(err, io.EOF) {
			_ = cmd.Process.Kill()
		}
		waitErr := cmd.Wait()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if waitErr != nil {
			err = waitErr
		}
		if stderr.Len() > 0 {
			err = fmt.Errorf("curl-impersonate failed: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil, diagnoseProxyTransportError(err, c.proxyURL)
	}
	body := &curlResponseBody{reader: reader, cmd: cmd, stderr: stderr}
	return &http.Response{
		Status:     fmt.Sprintf("%d %s", statusCode, statusText),
		StatusCode: statusCode,
		Header:     header,
		Body:       body,
		Request:    req,
	}, nil
}

func readRequestBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	defer req.Body.Close()
	return io.ReadAll(req.Body)
}

func readCurlResponseHeader(reader *bufio.Reader) (int, string, http.Header, error) {
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return 0, "", nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		if !strings.HasPrefix(strings.ToUpper(line), "HTTP/") {
			return 0, "", nil, fmt.Errorf("unexpected response prefix: %q", line)
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			return 0, "", nil, fmt.Errorf("bad status line: %q", line)
		}
		code, err := strconv.Atoi(parts[1])
		if err != nil {
			return 0, "", nil, err
		}
		statusText := strings.TrimSpace(strings.TrimPrefix(line, parts[0]+" "+parts[1]))
		header := http.Header{}
		for {
			hl, err := reader.ReadString('\n')
			if err != nil {
				return 0, "", nil, err
			}
			hl = strings.TrimRight(hl, "\r\n")
			if hl == "" {
				break
			}
			k, v, ok := strings.Cut(hl, ":")
			if !ok {
				continue
			}
			header.Add(textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(k)), strings.TrimSpace(v))
		}
		// A HTTPS proxy emits its CONNECT response before the origin response.
		if (code >= 100 && code < 200 && code != 101) || (code == 200 && strings.EqualFold(statusText, "Connection established")) {
			continue
		}
		return code, statusText, header, nil
	}
}

type curlResponseBody struct {
	reader *bufio.Reader
	cmd    *exec.Cmd
	stderr *bytes.Buffer
	once   sync.Once
	err    error
}

func (b *curlResponseBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if err == io.EOF {
		waitErr := b.wait()
		if waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}

func (b *curlResponseBody) Close() error {
	if b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
	}
	return b.wait()
}

func (b *curlResponseBody) wait() error {
	b.once.Do(func() {
		if err := b.cmd.Wait(); err != nil {
			if b.stderr != nil && b.stderr.Len() > 0 {
				b.err = fmt.Errorf("curl-impersonate failed: %w: %s", err, strings.TrimSpace(b.stderr.String()))
			} else {
				b.err = err
			}
		}
	})
	return b.err
}
