package machine_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/depot/depot-go/machine"
	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	"github.com/depot/depot-go/proto/depot/cli/v1/cliv1connect"
)

// Ensure a pending acquisition deadline cancels its in-flight health report,
// while a successful acquisition keeps reporting until Release.
func TestAcquireHealthReportingLifecycle(t *testing.T) {
	t.Run("pending timeout", func(t *testing.T) {
		service := newBuildHealthService(t, &cliv1.GetBuildKitConnectionResponse{
			Connection: &cliv1.GetBuildKitConnectionResponse_Pending{
				Pending: &cliv1.GetBuildKitConnectionResponse_PendingConnection{WaitMs: 30_000},
			},
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		worker, err := machine.Acquire(ctx, "pending-build", "test-token", "amd64")
		if worker != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire returned (%v, %v), want a deadline error", worker, err)
		}
		select {
		case <-service.connectionSent:
		default:
			t.Fatal("acquisition timed out before the server returned Pending")
		}
		service.waitForHealthCancellation(t)
	})

	t.Run("release active worker", func(t *testing.T) {
		service := newBuildHealthService(t, &cliv1.GetBuildKitConnectionResponse{
			Connection: &cliv1.GetBuildKitConnectionResponse_Active{
				Active: &cliv1.GetBuildKitConnectionResponse_ActiveConnection{
					Endpoint: "tcp://builder.example:443",
					// Acquire expects an active connection to include the TLS fields.
					CaCert: &cliv1.Cert{},
					Cert:   &cliv1.Cert{},
				},
			},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		worker, err := machine.Acquire(ctx, "active-build", "test-token", "amd64")
		if err != nil {
			t.Fatal(err)
		}

		cancel()
		select {
		case <-service.healthCanceled:
			t.Error("health reporting stopped when the successful acquisition context ended")
		case <-time.After(50 * time.Millisecond):
		}
		if err := worker.Release(); err != nil {
			t.Fatal(err)
		}
		service.waitForHealthCancellation(t)
	})
}

type buildHealthService struct {
	cliv1connect.UnimplementedBuildServiceHandler
	connection     *cliv1.GetBuildKitConnectionResponse
	connectionSent chan struct{}
	healthStarted  chan struct{}
	healthCanceled chan struct{}
}

func newBuildHealthService(t *testing.T, connection *cliv1.GetBuildKitConnectionResponse) *buildHealthService {
	t.Helper()
	service := &buildHealthService{
		connection:     connection,
		connectionSent: make(chan struct{}, 1),
		healthStarted:  make(chan struct{}, 1),
		healthCanceled: make(chan struct{}),
	}
	_, handler := cliv1connect.NewBuildServiceHandler(service)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(server.CloseClientConnections)
	t.Setenv("DEPOT_API_URL", server.URL)
	return service
}

func (s *buildHealthService) GetBuildKitConnection(ctx context.Context, _ *connect.Request[cliv1.GetBuildKitConnectionRequest]) (*connect.Response[cliv1.GetBuildKitConnectionResponse], error) {
	select {
	case <-s.healthStarted:
		s.connectionSent <- struct{}{}
		return connect.NewResponse(s.connection), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *buildHealthService) ReportBuildHealth(ctx context.Context, _ *connect.Request[cliv1.ReportBuildHealthRequest]) (*connect.Response[cliv1.ReportBuildHealthResponse], error) {
	s.healthStarted <- struct{}{}
	<-ctx.Done()
	close(s.healthCanceled)
	return nil, ctx.Err()
}

func (s *buildHealthService) waitForHealthCancellation(t *testing.T) {
	t.Helper()
	select {
	case <-s.healthCanceled:
	case <-time.After(time.Second):
		t.Fatal("in-flight health report was not canceled")
	}
}
