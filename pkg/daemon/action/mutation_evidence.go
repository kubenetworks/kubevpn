package action

import (
	"net/http"

	"k8s.io/client-go/rest"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

// mutationEvidenceFactory composes the retained REST transport so reads never
// count as side effects, while an attempted write conservatively retains cleanup
// ownership even if its response is lost.
type mutationEvidenceFactory struct {
	cmdutil.Factory
	operation *controlSessionOperation
}

func (f mutationEvidenceFactory) ToRESTConfig() (*rest.Config, error) {
	config, err := f.Factory.ToRESTConfig()
	if err != nil {
		return nil, err
	}
	config = rest.CopyConfig(config)
	previous := config.WrapTransport
	config.WrapTransport = func(transport http.RoundTripper) http.RoundTripper {
		if previous != nil {
			transport = previous(transport)
		}
		return mutationEvidenceTransport{base: transport, operation: f.operation}
	}
	return config, nil
}

type mutationEvidenceTransport struct {
	base      http.RoundTripper
	operation *controlSessionOperation
}

func (t mutationEvidenceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	switch request.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		t.operation.markManagerMutation()
	}
	return t.base.RoundTrip(request)
}
