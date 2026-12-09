// Copyright 2026 The Lattice Authors, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package policy provides the K8s-free policy evaluation core shared by both
// the standalone DB reconciler and the Kubernetes controller.
package policy

import (
	"context"
	"fmt"
	"strings"

	"github.com/alatticeio/lattice/internal/agent/infra"
)

// IdentityResolveFunc resolves identityRef names within a network to concrete IPs.
type IdentityResolveFunc func(ctx context.Context, network string, refs []string) []string

// Evaluator resolves []*infra.Policy into a *infra.FirewallRule with
// ALLOW-priority conflict resolution and a default-deny tail rule.
type Evaluator interface {
	Evaluate(ctx context.Context, currentPeer *infra.Peer, network *infra.Network, policies []*infra.Policy) (*infra.FirewallRule, error)
}

type ruleDecisionKey struct {
	peer     string
	port     int
	protocol string
}

type evaluator struct {
	resolveIdentities IdentityResolveFunc
}

// NewEvaluator constructs an Evaluator with an optional identity resolver.
func NewEvaluator(resolveIdentities IdentityResolveFunc) Evaluator {
	return &evaluator{resolveIdentities: resolveIdentities}
}

// NewEvaluatorWithoutIdentity constructs an Evaluator that skips identityRef
// resolution (used when callers pre-resolve identity selections into concrete IPs).
func NewEvaluatorWithoutIdentity() Evaluator {
	return &evaluator{}
}

func (e *evaluator) Evaluate(ctx context.Context, currentPeer *infra.Peer, network *infra.Network, policies []*infra.Policy) (*infra.FirewallRule, error) {
	if currentPeer == nil || network == nil {
		return nil, fmt.Errorf("currentPeer and network must not be nil")
	}

	peerIPByName := make(map[string]string, len(network.Peers))
	for _, p := range network.Peers {
		if p.Address != nil {
			peerIPByName[p.Name] = cleanIP(p.Address)
		}
	}

	result := &infra.FirewallRule{
		Platform: currentPeer.Platform,
		Ingress:  make([]infra.TrafficRule, 0),
		Egress:   make([]infra.TrafficRule, 0),
	}

	// decisions maps (peer, port, protocol) → "ALLOW" | "DENY".
	// ALLOW is sticky: once set it cannot be overwritten.
	ingressDecisions := make(map[ruleDecisionKey]string)
	egressDecisions := make(map[ruleDecisionKey]string)

	applyDecision := func(decisions map[ruleDecisionKey]string, rule *infra.Rule) {
		peers := e.resolveRulePeers(ctx, rule, peerIPByName, currentPeer.Name, network.NetworkName)
		for _, peer := range peers {
			k := ruleDecisionKey{peer: peer, port: rule.Port, protocol: rule.Protocol}
			if decisions[k] != "ALLOW" {
				decisions[k] = rule.Action
			}
		}
	}

	for _, pol := range policies {
		if pol == nil {
			continue
		}
		for _, rule := range pol.Ingress {
			if rule != nil {
				applyDecision(ingressDecisions, rule)
			}
		}
		for _, rule := range pol.Egress {
			if rule != nil {
				applyDecision(egressDecisions, rule)
			}
		}
	}

	for k, action := range ingressDecisions {
		result.Ingress = append(result.Ingress, infra.TrafficRule{
			ChainName: "LATTICE-INGRESS",
			Peers:     []string{k.peer},
			Port:      k.port,
			Protocol:  k.protocol,
			Action:    toIPTAction(action),
		})
	}

	for k, action := range egressDecisions {
		result.Egress = append(result.Egress, infra.TrafficRule{
			ChainName: "LATTICE-EGRESS",
			Peers:     []string{k.peer},
			Port:      k.port,
			Protocol:  k.protocol,
			Action:    toIPTAction(action),
		})
	}

	// Append default-deny tail rules (empty Peers = chain-tail DROP).
	result.Ingress = append(result.Ingress, infra.TrafficRule{
		ChainName: "LATTICE-INGRESS",
		Action:    "DROP",
	})
	result.Egress = append(result.Egress, infra.TrafficRule{
		ChainName: "LATTICE-EGRESS",
		Action:    "DROP",
	})

	return result, nil
}

func (e *evaluator) resolveRulePeers(ctx context.Context, rule *infra.Rule, peerIPByName map[string]string, currentPeerName, network string) []string {
	var peers []string
	for _, name := range rule.PeerNames {
		if name == currentPeerName {
			continue
		}
		if ip := peerIPByName[name]; ip != "" {
			peers = append(peers, ip)
		}
	}
	for _, cidr := range rule.CIDRs {
		if strings.TrimSpace(cidr) != "" {
			peers = append(peers, cidr)
		}
	}
	if len(rule.IdentityRefs) > 0 && e.resolveIdentities != nil {
		peers = append(peers, e.resolveIdentities(ctx, network, rule.IdentityRefs)...)
	}
	return peers
}

func cleanIP(ip *string) string {
	if ip == nil {
		return ""
	}
	if idx := strings.IndexByte(*ip, '/'); idx >= 0 {
		return (*ip)[:idx]
	}
	return *ip
}

func toIPTAction(action string) string {
	if strings.EqualFold(action, "ALLOW") {
		return "ACCEPT"
	}
	return "DROP"
}
