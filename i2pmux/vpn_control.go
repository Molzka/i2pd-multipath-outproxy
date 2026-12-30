package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"
)

// readPingRequests keeps at most the latest command. Oversized or malformed
// lines are discarded without allocating an unbounded line or stopping VPN.
func readPingRequests(ctx context.Context, input io.Reader, requests chan int64, done chan struct{}) {
	defer close(done)
	r := bufio.NewReaderSize(input, 256)
	oversized := false
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			oversized = true
			continue
		}
		if err != nil {
			return
		}
		if oversized {
			oversized = false
			continue
		}
		fields := strings.Fields(string(line))
		if len(fields) != 2 || fields[0] != "ping" {
			continue
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		// One producer: drain a superseded command if the consumer is busy.
		select {
		case <-requests:
		default:
		}
		select {
		case requests <- id:
		case <-ctx.Done():
			return
		}
	}
}

// serveVPNStatus is the sole JSON writer. A newer manual request cancels the
// current one and replaces the single pending ID; probes never form a backlog.
func serveVPNStatus(ctx context.Context, client *Client, input io.Reader, output io.Writer, interval time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	requests := make(chan int64, 1)
	inputDone := make(chan struct{})
	go readPingRequests(ctx, input, requests, inputDone)
	results := make(chan PingResult, 1)
	var pingCancel context.CancelFunc
	var pending int64
	startPing := func(id int64) {
		var pingCtx context.Context
		pingCtx, pingCancel = context.WithCancel(ctx)
		go func() { results <- client.Ping(pingCtx, id) }()
	}
	enc := json.NewEncoder(output)
	if err := enc.Encode(client.Status()); err != nil {
		return err
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case id := <-requests:
			if pingCancel != nil {
				pending = id
				pingCancel()
			} else {
				startPing(id)
			}
		case result := <-results:
			pingCancel()
			pingCancel = nil
			if err := enc.Encode(result); err != nil {
				return err
			}
			if pending != 0 {
				startPing(pending)
				pending = 0
			}
		case <-t.C:
			if err := enc.Encode(client.Status()); err != nil {
				return err
			}
		case <-inputDone:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}
