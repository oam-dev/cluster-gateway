package credentialprovider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/pem"
	"errors"
	"slices"
	"time"

	"k8s.io/klog/v2"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/schema"
)

const (
	maxIssues    = 20          // the cloud issues kept per cluster
	maxCAs       = 16          // the CAs held per cluster, and the most an answer may return
	maxShortText = 64          // the characters kept of a version, an issue code and an issue severity
	forcedEvery  = time.Minute // at most one describe per cluster after a rejected certificate
)

// Description is what is held for a cluster from its last DescribeCluster answers.
type Description struct {
	Endpoint string
	CA       []byte       // the CA bundle, PEM
	Cloud    *CloudStatus // nil when the provider does not describe clusters
}

// CloudStatus is the cloud's view of the cluster's control plane.
type CloudStatus struct {
	Phase      string // Ready, Updating, Degraded, Unavailable or Unknown
	Version    string
	Issues     []Issue
	ObservedAt time.Time
}

type Issue struct{ Code, Message, Severity string }

var phases = map[v1alpha1.Phase]string{
	v1alpha1.Phase_PHASE_READY:       "Ready",
	v1alpha1.Phase_PHASE_UPDATING:    "Updating",
	v1alpha1.Phase_PHASE_DEGRADED:    "Degraded",
	v1alpha1.Phase_PHASE_UNAVAILABLE: "Unavailable",
}

// answer is a checked DescribeCluster answer.
type answer struct {
	endpoint string
	cas      [][]byte // one PEM certificate each
	cloud    *CloudStatus
}

// description is the part of an entry that DescribeCluster refreshes. The endpoint and the concatenated bundle
// are in the entry's access.
type description struct {
	bundle      []heldCA
	cloud       *CloudStatus
	describedAt time.Time
	retryAt     time.Time // after a failed describe, no scheduled describe before this
	backoff     time.Duration
}

type heldCA struct {
	pem       []byte
	firstSeen time.Time
}

// dueAt is when the scheduled describe is due.
func (d description) dueAt(interval time.Duration) time.Time {
	if at := d.describedAt.Add(interval); at.After(d.retryAt) {
		return at
	}
	return d.retryAt
}

// described applies an answer of at most maxCAs CAs. A CA the answer did not return stays for retention after the
// newest CA held or returned was first seen, newest first, while fewer than maxCAs are held.
func (e *entry) described(a answer, now time.Time, retention time.Duration) {
	bundle := make([]heldCA, 0, len(a.cas)+len(e.desc.bundle))
	var newest time.Time
	for _, h := range e.desc.bundle {
		if h.firstSeen.After(newest) {
			newest = h.firstSeen
		}
	}
	for _, p := range a.cas {
		if slices.ContainsFunc(bundle, func(c heldCA) bool { return bytes.Equal(c.pem, p) }) {
			continue
		}
		c := heldCA{pem: p, firstSeen: now}
		if i := slices.IndexFunc(e.desc.bundle, func(h heldCA) bool { return bytes.Equal(h.pem, p) }); i >= 0 {
			c.firstSeen = e.desc.bundle[i].firstSeen
		}
		if c.firstSeen.After(newest) {
			newest = c.firstSeen
		}
		bundle = append(bundle, c)
	}
	var retained []heldCA
	for _, h := range e.desc.bundle {
		if now.Before(newest.Add(retention)) && !slices.ContainsFunc(bundle, func(c heldCA) bool { return bytes.Equal(c.pem, h.pem) }) {
			retained = append(retained, h)
		}
	}
	slices.SortStableFunc(retained, func(x, y heldCA) int { return y.firstSeen.Compare(x.firstSeen) })
	bundle = append(bundle, retained[:max(0, min(len(retained), maxCAs-len(bundle)))]...)
	bundle = bundle[:min(len(bundle), maxCAs)]
	var ca []byte
	for _, c := range bundle {
		ca = append(ca, c.pem...)
	}
	e.desc = description{bundle: bundle, cloud: a.cloud, describedAt: now}
	e.access.Endpoint, e.access.CA = a.endpoint, ca
}

// describeLater starts the scheduled describe, shared with the callers that find it due as well, and does not
// wait for it.
func (r *Resolver) describeLater(ctx context.Context, reg *registration, req Request, config []byte, s slot, key string, set settings) {
	r.cache.group.DoChan(key+"/describe", func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		defer cancel()
		// A round that ended just before this one may have described the cluster already.
		if e, ok := r.cache.peek(s, key); ok && !r.now().Before(e.desc.dueAt(set.describe)) {
			_, _ = r.redescribe(ctx, reg, req, config, s, key, set, set.describe/2)
		}
		return nil, nil
	})
}

// redescribe asks DescribeCluster again and applies the answer, fetching the credential again when the endpoint
// changed. A failed call or a refused answer changes nothing but the describe backoff. It reports whether the
// endpoint or the CA bundle changed.
func (r *Resolver) redescribe(ctx context.Context, reg *registration, req Request, config []byte, s slot, key string, set settings, maxAge time.Duration) (bool, *Error) {
	old, ok := r.cache.peek(s, key)
	if !ok {
		return false, nil
	}
	a, e := r.describe(ctx, reg, req, config, maxAge)
	moved := e == nil && a.endpoint != old.access.Endpoint
	var c credential
	if moved {
		c, e = r.credential(ctx, reg, req, config, a.endpoint)
	}
	now := r.now()
	if e != nil {
		klog.ErrorS(nil, "Provider describe failed", "provider", req.Provider, "cluster", req.Cluster,
			"reason", e.Reason, "code", e.code, "requestID", e.requestID)
		r.cache.update(s, key, func(cur *entry) {
			cur.desc.backoff = min(max(2*cur.desc.backoff, firstBackoff), maxBackoff)
			cur.desc.retryAt = now.Add(cur.desc.backoff)
		})
		return false, e
	}
	changed := false
	r.cache.update(s, key, func(cur *entry) {
		if cur.access.Endpoint != old.access.Endpoint {
			// Another describe moved the cluster meanwhile; this answer is older than the one applied. The
			// endpoint did change since the caller's request, so the caller retries rather than reporting CAMismatch.
			changed = true
			return
		}
		endpoint, ca := cur.access.Endpoint, cur.access.CA
		cur.described(a, now, set.retention)
		if moved {
			cur.setCredential(c, now)
		}
		changed = endpoint != cur.access.Endpoint || !bytes.Equal(ca, cur.access.CA)
	})
	return changed, nil
}

// CertificateRejected is called after the cluster's certificate failed verification against usedCA, the bundle
// Resolve returned for the failed request. When the bundle held now differs, the error is ProviderUnavailable with
// a retry hint of one second and no provider is called. Otherwise it describes the cluster again, asking the cloud,
// at most once a minute per cluster. The error is ProviderUnavailable with a retry hint of one second when the
// endpoint or the bundle changed, ProviderUnavailable when nothing is held or the last describe failed, CAMismatch
// otherwise, or the error Resolve would return now.
func (r *Resolver) CertificateRejected(ctx context.Context, req Request, usedCA []byte) error {
	reg, config, err := r.admit(ctx, req)
	if err != nil {
		return err
	}
	s, key, set := slot{req.Provider, req.Cluster}, cacheKey(req.Provider, req.Cluster, config), r.settings(req)
	held, ok := r.cache.peek(s, key)
	if !ok {
		return &Error{Reason: ReasonProviderUnavailable, Provider: req.Provider, Message: "nothing is held for cluster " + req.Cluster}
	}
	if !bytes.Equal(held.access.CA, usedCA) {
		return bundleChanged(req)
	}
	v, err := shared(ctx, &r.cache.group, key+"/forced", func(ctx context.Context) (any, error) {
		now, claimed, failed := r.now(), false, (*Error)(nil)
		r.cache.update(s, key, func(cur *entry) {
			if claimed = now.Sub(cur.forcedAt) >= forcedEvery; claimed {
				cur.forcedAt = now
			}
			failed = cur.forcedErr
		})
		switch {
		case !claimed && failed != nil:
			return nil, failed
		case !claimed:
			return false, nil
		}
		changed, e := r.redescribe(ctx, reg, req, config, s, key, set, 0)
		r.cache.update(s, key, func(cur *entry) { cur.forcedErr = e })
		if e != nil {
			return nil, e
		}
		return changed, nil
	})
	var e *Error
	switch {
	case errors.As(err, &e):
		return &Error{Reason: ReasonProviderUnavailable, Provider: req.Provider,
			Message: "describe cluster " + req.Cluster + " after its certificate was rejected: " + e.Message}
	case err != nil:
		return &Error{Reason: ReasonProviderUnavailable, Provider: req.Provider, Message: "the request ended before the provider answered: " + err.Error()}
	case v.(bool):
		return bundleChanged(req)
	}
	d, _ := r.Describe(req)
	return &Error{Reason: ReasonCAMismatch, Provider: req.Provider,
		Message: "the certificate of cluster " + req.Cluster + " at " + d.Endpoint + " does not verify against the CA bundle the provider returns"}
}

func bundleChanged(req Request) *Error {
	return &Error{Reason: ReasonProviderUnavailable, Provider: req.Provider, RetryAfterSeconds: 1,
		Message: "the endpoint or the CA bundle of cluster " + req.Cluster + " changed; retry the request"}
}

// Describe returns what is held for a cluster, without calling a provider.
func (r *Resolver) Describe(req Request) (Description, bool) {
	config, err := schema.Canonicalize(req.Config)
	if err != nil {
		return Description{}, false
	}
	e, ok := r.cache.peek(slot{req.Provider, req.Cluster}, cacheKey(req.Provider, req.Cluster, config))
	if !ok {
		return Description{}, false
	}
	d := Description{Endpoint: e.access.Endpoint, CA: bytes.Clone(e.access.CA)}
	if e.desc.cloud != nil {
		c := *e.desc.cloud
		c.Issues = slices.Clone(c.Issues)
		d.Cloud = &c
	}
	return d, true
}

// cloudStatus keeps at most maxIssues issues, with messages of at most maxProviderText characters, a version,
// codes and severities of at most maxShortText characters, and leaves out details_json.
func cloudStatus(d *v1alpha1.ClusterDescription) *CloudStatus {
	c := &CloudStatus{Phase: cmp.Or(phases[d.GetPhase()], "Unknown"), Version: cut(d.GetVersion(), maxShortText)}
	if d.GetObservedAt() != nil {
		c.ObservedAt = d.GetObservedAt().AsTime()
	}
	for _, i := range d.GetIssues()[:min(len(d.GetIssues()), maxIssues)] {
		c.Issues = append(c.Issues, Issue{Code: cut(i.GetCode(), maxShortText), Message: cut(i.GetMessage(), maxProviderText),
			Severity: cut(i.GetSeverity(), maxShortText)})
	}
	return c
}

func cut(s string, n int) string {
	r := []rune(s)
	return string(r[:min(len(r), n)])
}

// splitPEM returns each CERTIFICATE block of a PEM bundle on its own.
func splitPEM(b []byte) [][]byte {
	var out [][]byte
	for {
		var block *pem.Block
		if block, b = pem.Decode(b); block == nil {
			return out
		}
		if block.Type == "CERTIFICATE" {
			out = append(out, pem.EncodeToMemory(block))
		}
	}
}
