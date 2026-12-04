package machine

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/depot/depot-go/api"
	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	"github.com/depot/depot-go/proto/depot/cli/v1/cliv1connect"
	"github.com/moby/buildkit/client"
	"github.com/pkg/errors"
)

type Machine struct {
	BuildID  string
	Token    string
	Platform string

	Addr       string
	ServerName string
	CACert     string
	Cert       string
	Key        string

	client           *client.Client
	reportHealthCtx  context.Context
	stopReportHealth context.CancelFunc
	reportHealthDone chan struct{}
}

type EngineKind int

const (
	EngineKindBuildkit EngineKind = iota
	EngineKindDagger
)

// Platform can be "amd64" or "arm64".
// This reports health continually to the Depot API and waits for the buildkit
// machine and engine to be ready.  This can be canceled by canceling the context.
func Acquire(ctx context.Context, buildID, token, platform string) (*Machine, error) {
	return AcquireMachineEngine(ctx, buildID, token, platform, EngineKindBuildkit, "")
}

// Platform can be "amd64" or "arm64".
// This reports health continually to the Depot API and waits for the buildkit
// machine and engine to be ready.  This can be canceled by canceling the context.
func AcquireBuildkit(ctx context.Context, buildID, token, platform string) (*Machine, error) {
	return AcquireMachineEngine(ctx, buildID, token, platform, EngineKindBuildkit, "")
}

// Platform can be "amd64" or "arm64".
// This reports health continually to the Depot API and waits for the machine with the dagger version to be ready.
// This can be canceled by canceling the context.
func AcquireDagger(ctx context.Context, buildID, token, platform, engineVersion string) (*Machine, error) {
	return AcquireMachineEngine(ctx, buildID, token, platform, EngineKindDagger, engineVersion)
}

func AcquireMachineEngine(ctx context.Context, buildID, token, platform string, engineKind EngineKind, engineVersion string) (*Machine, error) {
	// Health reporting continues until Release even when acquisition is complete.
	healthCtx, stopHealth := context.WithCancel(context.Background())
	m := &Machine{
		BuildID:          buildID,
		Token:            token,
		Platform:         platform,
		reportHealthCtx:  healthCtx,
		stopReportHealth: stopHealth,
		reportHealthDone: make(chan struct{}),
	}

	go func() {
		defer close(m.reportHealthDone)
		err := m.ReportHealth()
		if err != nil {
			log.Printf("warning: failed to report health for %s machine: %v\n", m.Platform, err)
		}
	}()

	builderPlatform := cliv1.BuilderPlatform_BUILDER_PLATFORM_AMD64
	if strings.Contains(m.Platform, "arm") || strings.Contains(m.Platform, "aarch") {
		builderPlatform = cliv1.BuilderPlatform_BUILDER_PLATFORM_ARM64
	}

	client := api.NewBuildClient()
	req := cliv1.GetBuildKitConnectionRequest{
		BuildId:  m.BuildID,
		Platform: builderPlatform,
	}
	switch engineKind {
	case EngineKindBuildkit:
		req.RequiredEngine = &cliv1.GetBuildKitConnectionRequest_RequiredEngine{
			Engine: &cliv1.GetBuildKitConnectionRequest_RequiredEngine_Buildkit{
				Buildkit: &cliv1.GetBuildKitConnectionRequest_RequiredEngine_BuildKitEngine{},
			},
		}
	case EngineKindDagger:
		req.RequiredEngine = &cliv1.GetBuildKitConnectionRequest_RequiredEngine{
			Engine: &cliv1.GetBuildKitConnectionRequest_RequiredEngine_Dagger{
				Dagger: &cliv1.GetBuildKitConnectionRequest_RequiredEngine_DaggerEngine{Version: engineVersion},
			},
		}
	}

	for {
		resp, err := client.GetBuildKitConnection(ctx, api.WithAuthentication(connect.NewRequest(&req), m.Token))
		if err != nil {
			_ = m.Release()
			return nil, err
		}

		switch connection := resp.Msg.Connection.(type) {
		case *cliv1.GetBuildKitConnectionResponse_Active:
			m.Addr = connection.Active.Endpoint
			m.ServerName = connection.Active.ServerName
			m.CACert = connection.Active.CaCert.Cert
			m.Cert = connection.Active.Cert.Cert
			m.Key = connection.Active.Cert.Key
			return m, nil
		case *cliv1.GetBuildKitConnectionResponse_Pending:
			select {
			case <-time.After(time.Duration(connection.Pending.WaitMs) * time.Millisecond):
			case <-ctx.Done():
				_ = m.Release()
				return nil, ctx.Err()
			}
			continue
		}
	}
}

func (m *Machine) ReportHealth() error {
	var builderPlatform cliv1.BuilderPlatform
	switch m.Platform {
	case "amd64":
		builderPlatform = cliv1.BuilderPlatform_BUILDER_PLATFORM_AMD64
	case "arm64":
		builderPlatform = cliv1.BuilderPlatform_BUILDER_PLATFORM_ARM64
	default:
		return errors.Errorf("unsupported platform: %s", m.Platform)
	}

	ctx := m.reportHealthCtx
	if ctx == nil {
		ctx = context.Background()
	}
	client := api.NewBuildClient()
	for ctx.Err() == nil {
		err := m.doReportHealth(ctx, client, builderPlatform)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return nil
			}
			fmt.Printf("error reporting health: %s", err.Error())
			client = api.NewBuildClient()
		}
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

func (m *Machine) doReportHealth(ctx context.Context, client cliv1connect.BuildServiceClient, builderPlatform cliv1.BuilderPlatform) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req := cliv1.ReportBuildHealthRequest{BuildId: m.BuildID, Platform: builderPlatform}
	_, err := client.ReportBuildHealth(ctx, api.WithAuthentication(connect.NewRequest(&req), m.Token))
	return err
}

func (m *Machine) Release() error {
	if m.stopReportHealth != nil {
		m.stopReportHealth()
		<-m.reportHealthDone
	}
	if m.client != nil {
		return m.client.Close()
	}
	return nil
}

func (m *Machine) Client(ctx context.Context) (*client.Client, error) {
	if m.client != nil {
		return m.client, nil
	}

	opts := []client.ClientOpt{
		client.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			addr = strings.TrimPrefix(addr, "tcp://")
			return net.Dial("tcp", addr)
		}),
	}

	// We create all these files as buildkit does not allow control of the gRPC client
	// without using overly restrictive private structs.
	if m.Cert != "" {
		file, err := os.CreateTemp("", "depot-cert")
		if err != nil {
			return nil, errors.Wrap(err, "failed to create temp file")
		}
		defer func() { _ = file.Close() }()
		err = os.WriteFile(file.Name(), []byte(m.Cert), 0600)
		if err != nil {
			return nil, errors.Wrap(err, "failed to write cert to temp file")
		}
		cert := file.Name()

		file, err = os.CreateTemp("", "depot-key")
		if err != nil {
			return nil, errors.Wrap(err, "failed to create temp file")
		}
		defer func() { _ = file.Close() }()
		err = os.WriteFile(file.Name(), []byte(m.Key), 0600)
		if err != nil {
			return nil, errors.Wrap(err, "failed to write key to temp file")
		}
		key := file.Name()

		file, err = os.CreateTemp("", "depot-ca-cert")
		if err != nil {
			return nil, errors.Wrap(err, "failed to create temp file")
		}
		defer func() { _ = file.Close() }()
		err = os.WriteFile(file.Name(), []byte(m.CACert), 0600)
		if err != nil {
			return nil, errors.Wrap(err, "failed to write CA cert to temp file")
		}
		caCert := file.Name()

		opts = append(opts, client.WithCredentials(cert, key), client.WithServerConfig(m.ServerName, caCert))
	}

	c, err := client.New(ctx, m.Addr, opts...)
	if err != nil {
		return nil, err
	}

	m.client = c
	return c, nil
}

func (m *Machine) CheckReady(ctx context.Context) (*client.Client, error) {
	client, err := m.Client(ctx)
	if err != nil {
		return client, err
	}

	// TODO: Switch to gRPC Healthchecks after exposing the client in the client.
	_, err = client.ListWorkers(ctx)
	return client, err
}

// Connect waits until the buildkitd is ready to accept connections.
// It tries to connect to the buildkitd every one second until it succeeds or
// the context is canceled.
func (m *Machine) Connect(ctx context.Context) (*client.Client, error) {
	var (
		client *client.Client
		err    error
	)
	client, err = m.CheckReady(ctx)
	if err == nil {
		return client, nil
	}

	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out connecting to machine: %w", err)
			}
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}

		client, err = m.CheckReady(ctx)
		if err == nil {
			return client, nil
		}
	}
}
