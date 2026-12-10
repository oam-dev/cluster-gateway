// Command fake-provider serves the fake credential provider.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/pflag"
	"k8s.io/utils/clock"

	"github.com/oam-dev/cluster-gateway/credential-providers/examples/fake"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
)

func main() {
	var o sdk.Options
	sdk.BindFlags(pflag.CommandLine, &o)
	pflag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := sdk.Run(ctx, fake.NewProvider(fake.NewCloud(clock.RealClock{})), o)
	stop()
	if err != nil {
		slog.Error("fake provider stopped", "error", err)
		os.Exit(1)
	}
}
