package follow

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// Metrics registers the follow's gauge on the service's meter:
// qits.githost.follow.last_success, the Unix time in seconds of the last
// reconcile that went through (absent until one has).
func Metrics(f *Follower) error {
	_, err := otel.Meter("qits-githost-goservice").Int64ObservableGauge("qits.githost.follow.last_success",
		metric.WithDescription("When the repository follow last reconciled with qits-projects"),
		metric.WithUnit("s"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if t := f.Status().LastSuccess; !t.IsZero() {
				o.Observe(t.Unix())
			}
			return nil
		}))
	return err
}
