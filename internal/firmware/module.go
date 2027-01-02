// Package firmware implements Minimal Firmware Updates for PCL.
package firmware

import (
	"context"
	_ "embed"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/prusa3d/prusa-connect/sdk/wire"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

const (
	moduleVersion = "0.3.0"
	agent         = "Minimal-Firmware-Updates/" + moduleVersion
)

//go:embed openapi.json
var spec []byte

// Serve runs the PCL extension protocol over the host's duplex channel.
func Serve(channel io.ReadWriter) error {
	line, err := (wire.Handshake{Protocol: wire.ProtocolMajor, MinMinor: wire.MinMinor, MaxMinor: wire.MaxMinor, Address: wire.StdioAddress}).Line()
	if err != nil {
		return err
	}
	if _, err = io.WriteString(channel, line); err != nil {
		return err
	}
	methods := wirerpc.Methods{}
	conn, err := wirerpc.NewConn(channel, wirerpc.Options{Role: wirerpc.RoleChild, Methods: methods})
	if err != nil {
		return err
	}

	bus := busapi.NewClient(conn)
	lifetime, stop := context.WithCancel(context.Background())
	app := &service{
		lifetime: lifetime, devices: deviceapi.NewClient(conn), access: accessapi.NewClient(conn),
		subscribe: func(ctx context.Context, params busapi.SubscribeParams, apply func(busapi.Window) error) error {
			return busapi.Subscribe(ctx, conn, params, apply)
		},
		changed: make(chan struct{}, 1),
	}
	defer func() {
		stop()
		app.workers.Wait()
		app.close()
	}()
	methods[wirerpc.MethodInfo] = func(context.Context, wirerpc.Call) (any, error) {
		return routesapi.Describe(wirerpc.Info{Name: "minimal-firmware-updates", Version: moduleVersion, Contract: wirerpc.Contract, Serves: []wirerpc.Method{wirerpc.MethodConfigure}}, spec)
	}
	methods[wirerpc.MethodConfigure] = wirerpc.ConfigureGranted(func(_ context.Context, _ struct{}, grants wirerpc.Grants) error {
		if grants.Data == "" {
			return errors.New("a data directory is required")
		}
		client := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: allowAssetRedirect}
		app.cache = newCache(grants.Data, client)
		app.workers.Go(func() { app.cache.cleanImages(lifetime) })
		app.workers.Go(func() {
			app.announce(lifetime, func(ctx context.Context) error { return bus.Emit(ctx, "progress", "", struct{}{}) })
		})
		app.workers.Go(func() {
			app.cache.run(lifetime, func(ctx context.Context) error {
				return bus.Emit(ctx, "catalog", "", struct{}{})
			})
		})
		return nil
	})
	methods[wirerpc.MethodShutdown] = func(context.Context, wirerpc.Call) (any, error) {
		stop()
		return nil, nil
	}
	methods[routesapi.MethodServe] = routesapi.Serve(app.routes())
	return conn.Serve(context.Background())
}
