package util

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/wencaiwulue/kubevpn/v2/pkg/util/httputil"
)

// DownloadFileWithName downloads a file using a background operation for compatibility.
func DownloadFileWithName(uri, name string) (string, error) {
	return DownloadFileWithNameContext(context.Background(), uri, name)
}

// DownloadFileStream downloads a response using a background operation for compatibility.
func DownloadFileStream(uri string) ([]byte, error) {
	return DownloadFileStreamContext(context.Background(), uri)
}

func getWithRetry(ctx context.Context, uri string) (*http.Response, error) {
	return httputil.Get(ctx, nil, uri)
}

// DownloadFileWithNameContext downloads the file at uri into a temporary directory.
func DownloadFileWithNameContext(ctx context.Context, uri, name string) (string, error) {
	resp, err := getWithRetry(ctx, uri)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading file %s failed. status code: %d, expected: %d", uri, resp.StatusCode, http.StatusOK)
	}
	dir, err := os.MkdirTemp("", "")
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, name)
	out, err := os.Create(file)
	if err != nil {
		return "", err
	}
	defer out.Close()
	if _, err = io.Copy(out, resp.Body); err != nil {
		return "", fmt.Errorf("failed to save file %s: %w", file, err)
	}
	return file, nil
}

// DownloadFileStreamContext downloads the file at uri and returns its contents.
func DownloadFileStreamContext(ctx context.Context, uri string) ([]byte, error) {
	resp, err := getWithRetry(ctx, uri)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading file %s failed. status code: %d, expected: %d", uri, resp.StatusCode, http.StatusOK)
	}
	return io.ReadAll(resp.Body)
}
