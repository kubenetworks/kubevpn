package main

import (
	"context"
	"net/http"

	"github.com/wencaiwulue/kubevpn/v2/pkg/util/httputil"
)

func getWithRetry(uri string) (*http.Response, error) {
	return httputil.Get(context.Background(), nil, uri)
}
