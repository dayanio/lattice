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

package controller

import (
	"github.com/alatticeio/lattice/internal/policy"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PolicyEvaluator resolves []*infra.Policy into a *infra.FirewallRule with
// ALLOW-priority conflict resolution and a default-deny tail rule.
type PolicyEvaluator = policy.Evaluator

// NewPolicyEvaluator returns a PolicyEvaluator with ALLOW-priority conflict resolution.
func NewPolicyEvaluator() PolicyEvaluator {
	r := NewIdentityResolver()
	return policy.NewEvaluator(r.ResolveIdentities)
}

// NewPolicyEvaluatorWithoutIdentity returns a PolicyEvaluator that never
// resolves IdentityRefs — for callers that pre-resolve identity selections
// into concrete IPs (the standalone netmap calculator).
func NewPolicyEvaluatorWithoutIdentity() PolicyEvaluator {
	return policy.NewEvaluatorWithoutIdentity()
}

// NewPolicyEvaluatorWithClient returns a PolicyEvaluator with a client for identity resolution.
func NewPolicyEvaluatorWithClient(c client.Client) PolicyEvaluator {
	r := NewIdentityResolverWithClient(c)
	return policy.NewEvaluator(r.ResolveIdentities)
}
