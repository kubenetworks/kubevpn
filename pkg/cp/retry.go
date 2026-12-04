package cp

import (
	"context"
	"io"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

var copyRetryBackoff = wait.Backoff{
	Duration: 500 * time.Millisecond,
	Factor:   2,
	Cap:      5 * time.Second,
}

func (o *CopyOptions) retryCopyFromPod(ctx context.Context, src fileSpec, dest localPath) error {
	delay := copyRetryBackoff.Duration
	for retries := 0; ; {
		err := o.copyFromPod(ctx, src, dest)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == io.EOF || !util.IsTransientExecStreamErr(err) {
			return err
		}
		if o.MaxTries >= 0 && retries >= o.MaxTries {
			return err
		}
		retries++
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(time.Duration(float64(delay)*copyRetryBackoff.Factor), copyRetryBackoff.Cap)
	}
}
