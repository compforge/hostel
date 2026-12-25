//go:build linux

package netns

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/qiankunli/go-stdx/randx"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/ports"
)

type linuxBackend struct {
	publicGID       int
	mtu             int
	store           *allocation.Store
	ports           *ports.Manager
	mu              sync.Mutex
	ip, nft         string
	prefix          string
	resolvers       []string
	resolverOptions string
	endpoints       map[string]*linuxEndpoint
}

func (b *linuxBackend) Create(ctx context.Context, key string) (Endpoint, error) {
	gateway, address, err := b.allocate(ctx)
	if err != nil {
		return nil, err
	}
	suffix := randx.Hex(2)
	ep := &linuxEndpoint{owner: b, name: b.prefix + suffix, link: b.prefix + suffix, peer: "np" + randx.Hex(4), gateway: gateway, address: address}
	ep.record, err = b.store.Add(allocation.Record{Kind: allocation.KindNetNS, Key: key, Name: ep.name, Link: ep.link, Peer: ep.peer})
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.endpoints[ep.name] = ep
	b.mu.Unlock()
	if err = ep.create(ctx); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cleanupErr := ep.Close(cleanupCtx)
		cancel()
		return nil, errors.Join(err, cleanupErr)
	}
	return ep, nil
}

func (b *linuxBackend) Close(ctx context.Context) error {
	b.mu.Lock()
	endpoints := make([]*linuxEndpoint, 0, len(b.endpoints))
	for _, endpoint := range b.endpoints {
		endpoints = append(endpoints, endpoint)
	}
	b.mu.Unlock()
	var err error
	for _, endpoint := range endpoints {
		err = errors.Join(err, endpoint.Close(ctx))
	}
	return err
}
