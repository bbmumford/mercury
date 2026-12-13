/*
 * Copyright (c) 2026 Brandon Miller-Mumford.
 * Licensed under the MIT License; see LICENSE.
 */

package mesh

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbmumford/diststore/onchain"
	"github.com/bbmumford/diststore/resolve"
	"github.com/bbmumford/mercury/internal/swarmtopic"
	"github.com/bbmumford/swarm"
)

// fakeNode is a loopback swarm node whose requests are answered by the
// handlers of named peers (peers) and recorded (asked); HandleRequests keeps
// one handler per topic, as swarm does (swarm.ErrHandlerExists).
type fakeNode struct {
	*swarmtopic.Loopback

	mu       sync.Mutex
	handlers map[swarm.Topic]swarm.RequestHandler
	peers    map[swarm.NodeID]swarm.RequestHandler
	asked    []fakeAsk
}

type fakeAsk struct {
	topic       swarm.Topic
	opts        swarm.RequestOptions
	hadDeadline bool
}

func newFakeNode() *fakeNode {
	return &fakeNode{
		Loopback: swarmtopic.NewLoopback("self"),
		handlers: make(map[swarm.Topic]swarm.RequestHandler),
		peers:    make(map[swarm.NodeID]swarm.RequestHandler),
	}
}

func (n *fakeNode) Request(ctx context.Context, topic swarm.Topic, body []byte, opts swarm.RequestOptions) ([]swarm.Response, error) {
	_, hasDeadline := ctx.Deadline()
	n.mu.Lock()
	n.asked = append(n.asked, fakeAsk{topic: topic, opts: opts, hadDeadline: hasDeadline})
	peers := make(map[swarm.NodeID]swarm.RequestHandler, len(n.peers))
	for id, h := range n.peers {
		peers[id] = h
	}
	n.mu.Unlock()
	if !hasDeadline {
		return nil, swarm.ErrNoDeadline
	}
	var out []swarm.Response
	for id, h := range peers {
		if opts.To != "" && id != opts.To {
			continue
		}
		b, err := h(ctx, swarm.Request{Topic: topic, From: "self", To: opts.To, Body: body})
		r := swarm.Response{From: id, Body: b}
		if err != nil {
			r = swarm.Response{From: id, Err: err.Error()}
		}
		out = append(out, r)
	}
	return out, nil
}

func (n *fakeNode) HandleRequests(topic swarm.Topic, h swarm.RequestHandler) (swarm.Unsubscribe, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.handlers[topic]; ok {
		return nil, swarm.ErrHandlerExists
	}
	n.handlers[topic] = h
	return func() {
		n.mu.Lock()
		delete(n.handlers, topic)
		n.mu.Unlock()
	}, nil
}

// A storage challenge is a request addressed to the holder alone, bounded to
// one answer, and Ask returns that holder's answer.
func TestChallengeIsAddressedToTheHolder(t *testing.T) {
	n := newFakeNode()
	n.peers["holder-1"] = func(context.Context, swarm.Request) ([]byte, error) { return []byte("proof"), nil }
	n.peers["other"] = func(context.Context, swarm.Request) ([]byte, error) { return []byte("not-the-holder"), nil }
	tr := &challengeTransport{node: n, topic: onchain.TopicBlobChallenge}
	got, err := tr.Ask(context.Background(), "holder-1", []byte("challenge"))
	if err != nil || string(got) != "proof" {
		t.Fatalf("Ask = %q, %v; want the holder's proof", got, err)
	}
	if len(n.asked) != 1 {
		t.Fatalf("%d requests, want 1", len(n.asked))
	}
	a := n.asked[0]
	if a.topic != swarm.Topic(onchain.TopicBlobChallenge) || a.opts.To != "holder-1" || a.opts.MaxResponses != 1 || !a.hadDeadline {
		t.Fatalf("request %+v, want plutus.blob.challenge To holder-1, bound 1, with a deadline", a)
	}
}

// An answer from a node other than the addressed holder is never taken as
// the holder's proof.
func TestChallengeIgnoresAnAnswerFromAnotherNode(t *testing.T) {
	tr := &challengeTransport{node: answeringNode{from: "intruder", body: []byte("forged")}, topic: onchain.TopicBlobChallenge}
	got, err := tr.Ask(context.Background(), "holder-1", []byte("challenge"))
	if err != nil || got != nil {
		t.Fatalf("Ask = %q, %v; want no answer", got, err)
	}
}

// A holder's refusal comes back as an error naming it.
func TestChallengeRefusalIsAnError(t *testing.T) {
	n := newFakeNode()
	n.peers["holder-1"] = func(context.Context, swarm.Request) ([]byte, error) { return nil, errors.New("no such piece") }
	tr := &challengeTransport{node: n, topic: onchain.TopicBlobChallenge}
	if _, err := tr.Ask(context.Background(), "holder-1", nil); err == nil || !strings.Contains(err.Error(), "holder-1") {
		t.Fatalf("Ask = %v, want a refusal naming holder-1", err)
	}
}

// answeringNode answers every request with one fixed response.
type answeringNode struct {
	from swarm.NodeID
	body []byte
}

func (a answeringNode) Request(context.Context, swarm.Topic, []byte, swarm.RequestOptions) ([]swarm.Response, error) {
	return []swarm.Response{{From: a.from, Body: a.body}}, nil
}

func (answeringNode) HandleRequests(swarm.Topic, swarm.RequestHandler) (swarm.Unsubscribe, error) {
	return func() {}, nil
}

// The resolver's find goes along the eager tree (no addressee) and gathers
// every answer with a body; a refusal is not an answer.
func TestTreeQueryAsksTheTreeAndDropsRefusals(t *testing.T) {
	n := newFakeNode()
	n.peers["a"] = func(context.Context, swarm.Request) ([]byte, error) { return []byte("A"), nil }
	n.peers["b"] = func(context.Context, swarm.Request) ([]byte, error) { return nil, errors.New("busy") }
	got, err := treeQuery{node: n}.Query(context.Background(), resolve.TopicBlobFind, []byte("find"))
	if err != nil || len(got) != 1 || string(got[0]) != "A" {
		t.Fatalf("Query = %q, %v; want [A]", got, err)
	}
	if a := n.asked[0]; a.opts.To != "" || a.topic != swarm.Topic(resolve.TopicBlobFind) || !a.hadDeadline {
		t.Fatalf("request %+v, want a tree request on %s with a deadline", a, resolve.TopicBlobFind)
	}
}

type echoResponder struct{ from, topic string }

func (e *echoResponder) OnMessage(_ context.Context, from, topic string, payload []byte) ([]byte, error) {
	e.from, e.topic = from, topic
	return append([]byte("re:"), payload...), nil
}

// A served topic answers with the responder, which sees the asking node as
// from; Stop's removal lets a Runtime built again on the same node serve the
// topic once more.
func TestServeRequestsAnswersAndStopServingFreesTheTopic(t *testing.T) {
	n := newFakeNode()
	r := &Runtime{cfg: Config{Node: n}}
	e := &echoResponder{}
	if err := r.serveRequests(onchain.TopicBlobChallenge, e); err != nil {
		t.Fatal(err)
	}
	h := n.handlers[swarm.Topic(onchain.TopicBlobChallenge)]
	if h == nil {
		t.Fatal("no handler installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	b, err := h(ctx, swarm.Request{Topic: swarm.Topic(onchain.TopicBlobChallenge), From: "asker", Body: []byte("x")})
	if err != nil || string(b) != "re:x" || e.from != "asker" {
		t.Fatalf("answer %q, %v, from %q; want re:x from asker", b, err, e.from)
	}
	r.stopServing()
	again := &Runtime{cfg: Config{Node: n}}
	if err := again.serveRequests(onchain.TopicBlobChallenge, e); err != nil {
		t.Fatalf("serving again after stopServing: %v", err)
	}
}

// Every role gossips, asks or answers on the host node, so a Config without
// one is refused before anything is built.
func TestValidateRefusesAConfigWithoutANode(t *testing.T) {
	cfg := minimalConfig(t.TempDir())
	cfg.Node = nil
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "Node") {
		t.Fatalf("Validate = %v, want a refusal naming Config.Node", err)
	}
}
