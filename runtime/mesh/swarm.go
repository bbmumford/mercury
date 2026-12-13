/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package mesh

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bbmumford/mercury/internal/swarmtopic"
	plutus "github.com/bbmumford/plutus"
	"github.com/bbmumford/swarm"
)

// Node is the swarm node the host hands to NewRuntime in Config.Node: minerva,
// plutus and mercury carry their topics on it, and the storage roles ask and
// answer on it. On an ORBTR host it is the machine's one device-mesh node, so
// its NodeID is the device key's and its TrustCheck is the device mesh's own
// gate; authorship rides in the payloads, which carry their author's
// minerva-identity signature, and every handler refuses one whose signature
// fails. The node swarm.New returns implements it.
type Node interface {
	plutus.Node
	swarm.Requester
}

// requestTimeout bounds a request whose context carries no deadline, which
// swarm refuses (swarm.ErrNoDeadline).
const requestTimeout = 10 * time.Second

func withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, requestTimeout)
}

// challengeTransport implements onchain.ChallengeTransport over swarm
// requests: Ask addresses the challenge to the holder by its swarm NodeID, so
// only that node answers, and returns the holder's answer. A refusal comes
// back as an error naming the holder.
type challengeTransport struct {
	node  swarm.Requester
	topic string
}

func (t *challengeTransport) Ask(ctx context.Context, peerID string, payload []byte) ([]byte, error) {
	if t.node == nil {
		return nil, errors.New("mesh: challenge transport has no node")
	}
	if peerID == "" {
		return nil, errors.New("mesh: a challenge needs the holder's NodeID")
	}
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	holder := swarm.NodeID(peerID)
	answers, err := t.node.Request(ctx, swarm.Topic(t.topic), payload, swarm.RequestOptions{To: holder, MaxResponses: 1})
	if err != nil {
		return nil, err
	}
	for _, a := range answers {
		if a.From != holder {
			continue
		}
		if a.Err != "" {
			return nil, fmt.Errorf("mesh: holder %s refused the challenge: %s", peerID, a.Err)
		}
		if len(a.Body) > 0 {
			return a.Body, nil
		}
	}
	return nil, nil
}

// treeQuery implements diststore's transport.RequestTopic over swarm
// requests. Query first asks this node's own handler for topic (local): a
// swarm request reaches only other nodes, so without it a node never finds
// what it holds itself. When that handler answers with a body, the answer is
// returned and the tree is not asked. Otherwise Query asks every node the
// request reaches on the eager tree and returns each answer that carries a
// body, up to swarm's default response bound. A refusal is not an answer.
type treeQuery struct {
	node  swarm.Requester
	local func(topic string) topicResponder
}

func (q treeQuery) Query(ctx context.Context, topic string, payload []byte) ([][]byte, error) {
	if q.node == nil {
		return nil, errors.New("mesh: query transport has no node")
	}
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	if q.local != nil {
		if h := q.local(topic); h != nil {
			if b, err := h.OnMessage(ctx, "", topic, payload); err == nil && len(b) > 0 {
				return [][]byte{b}, nil
			}
		}
	}
	answers, err := q.node.Request(ctx, swarm.Topic(topic), payload, swarm.RequestOptions{})
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, a := range answers {
		if a.Err == "" && len(a.Body) > 0 {
			out = append(out, a.Body)
		}
	}
	return out, nil
}

// broadcastTopic implements diststore's transport.PublishTopic: a have
// advertisement is broadcast, delivered once and never stored.
type broadcastTopic struct {
	node swarm.Broadcaster
}

func (b broadcastTopic) Publish(topic string, payload []byte) error {
	if b.node == nil {
		return errors.New("mesh: publish transport has no node")
	}
	return b.node.Broadcast(swarm.Topic(topic), payload)
}

// topicResponder is the answer side diststore's resolver and challenge
// responder implement: from is the asking node's NodeID.
type topicResponder interface {
	OnMessage(ctx context.Context, from string, topic string, payload []byte) ([]byte, error)
}

// serveRequests makes h this node's answer to topic's requests, from the tree
// and from this node's own tree queries (localHandler), and records the
// removal for Stop, so a Runtime built again on the same host node can serve
// the topic once more.
func (r *Runtime) serveRequests(topic string, h topicResponder) error {
	stop, err := r.cfg.Node.HandleRequests(swarm.Topic(topic), func(ctx context.Context, req swarm.Request) ([]byte, error) {
		return h.OnMessage(ctx, string(req.From), string(req.Topic), req.Body)
	})
	if err != nil {
		return fmt.Errorf("mesh: serve %s: %w", topic, err)
	}
	r.mu.Lock()
	r.requestStops = append(r.requestStops, stop)
	if r.localHandlers == nil {
		r.localHandlers = make(map[string]topicResponder)
	}
	r.localHandlers[topic] = h
	r.mu.Unlock()
	return nil
}

// localHandler returns this node's own answer to topic, or nil when it serves
// none.
func (r *Runtime) localHandler(topic string) topicResponder {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.localHandlers[topic]
}

// subscribe subscribes rcv to topic on the host's node and records the
// release for Stop.
func (r *Runtime) subscribe(topic string, rcv swarmtopic.Receiver) error {
	unsub, err := swarmtopic.Subscribe(r.cfg.Node, topic, rcv)
	if err != nil {
		return fmt.Errorf("mesh: subscribe %s: %w", topic, err)
	}
	r.mu.Lock()
	r.requestStops = append(r.requestStops, unsub)
	r.mu.Unlock()
	return nil
}

// stopServing removes every request handler serveRequests installed and every
// subscription subscribe made.
func (r *Runtime) stopServing() {
	r.mu.Lock()
	stops := r.requestStops
	r.requestStops = nil
	r.localHandlers = nil
	r.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
}
