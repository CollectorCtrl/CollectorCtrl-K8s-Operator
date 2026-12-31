// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 CollectorCtrl

package webhook

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Certificate file names controller-runtime's webhook server expects.
const (
	CertFile = "tls.crt"
	KeyFile  = "tls.key"
)

// caFile keeps the CA next to the serving certificate for a container restart.
const caFile = "ca.crt"

// CertificateValidity is how long a serving certificate and its CA last. They
// are replaced when a third of it is left.
const CertificateValidity = 90 * 24 * time.Hour

// Certificates returns the CA of the serving certificate in dir and when to
// replace it. A certificate that a restarted container finds there is used
// again; otherwise a new one is written. Every pod has its own CA, whose key
// is never stored, and all of them are in the webhook configuration.
func Certificates(dir string, dnsNames []string, validity time.Duration) (ca []byte, renewAt time.Time, err error) {
	if ca, renewAt, ok := loadCertificates(dir, dnsNames, validity); ok {
		return ca, renewAt, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, time.Time{}, err
	}
	c, err := newCertificates(dnsNames, validity)
	if err != nil {
		return nil, time.Time{}, err
	}
	return c.ca, c.renewAt, c.write(dir)
}

func loadCertificates(dir string, dnsNames []string, validity time.Duration) ([]byte, time.Time, bool) {
	ca, err := os.ReadFile(filepath.Join(dir, caFile)) //nolint:gosec // the operator's own directory
	if err != nil {
		return nil, time.Time{}, false
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile))
	if err != nil {
		return nil, time.Time{}, false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, time.Time{}, false
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	for _, name := range dnsNames {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots}); err != nil {
			return nil, time.Time{}, false
		}
	}
	renewAt := leaf.NotAfter.Add(-validity / 3)
	return ca, renewAt, time.Now().Before(renewAt)
}

type certificates struct {
	ca, cert, key []byte
	renewAt       time.Time
}

func (c *certificates) write(dir string) error {
	for _, f := range []struct {
		name string
		data []byte
	}{{caFile, c.ca}, {CertFile, c.cert}, {KeyFile, c.key}} {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// newCertificates makes a CA and a serving certificate signed by it.
func newCertificates(dnsNames []string, validity time.Duration) (*certificates, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "collectorctrl-operator-webhook-ca", Organization: []string{"CollectorCtrl"}}, //nolint:misspell // Go's field name
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(validity),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		return nil, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return &certificates{ca: caPEM, cert: certPEM, key: keyPEM, renewAt: srvTmpl.NotAfter.Add(-validity / 3)}, nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}

// maxCAs bounds the CA bundle. A pod removes its CA when it stops; only one
// that is killed leaves it behind until it expires.
const maxCAs = 30

// CABundlePublisher keeps this pod's CA in the operator's
// MutatingWebhookConfiguration, next to those of the other webhook pods, and
// replaces the certificate before it expires. It retries until the
// configuration exists (Helm may create it after the pod) and re-checks
// periodically, because recreating the configuration drops the bundle.
type CABundlePublisher struct {
	// Reader reads the configuration uncached: the operator may list but not
	// watch webhook configurations, so the cached client cannot be used.
	Reader   client.Reader
	Client   client.Client
	Name     string
	CABundle []byte
	Interval time.Duration

	// Dir, DNSNames and RenewAt are for the renewal; without Dir there is none.
	Dir      string
	DNSNames []string
	RenewAt  time.Time
	Validity time.Duration
	// Settle is how long the API servers may take to notice a new CA (default
	// 10 seconds).
	Settle time.Duration

	ready atomic.Bool
}

// NeedLeaderElection: the webhook server runs on every replica, so does this.
func (p *CABundlePublisher) NeedLeaderElection() bool { return false }

// Ready is a readiness check: before the API servers know the CA they cannot
// call this pod, and the pods they create meanwhile would miss the agent.
func (p *CABundlePublisher) Ready(*http.Request) error {
	if !p.ready.Load() {
		return errors.New("the API server does not know this pod's CA yet")
	}
	return nil
}

// Start implements manager.Runnable.
func (p *CABundlePublisher) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("webhook-ca")
	interval, settle := p.Interval, p.Settle
	if interval <= 0 {
		interval = time.Minute
	}
	if settle <= 0 {
		settle = 10 * time.Second
	}
	sleep := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	defer p.withdraw(log)
	for {
		changed, err := p.Publish(ctx)
		wait := interval
		switch {
		case err != nil:
			log.Info("webhook configuration not updated yet", "name", p.Name, "error", err.Error())
			wait = 5 * time.Second
		case changed:
			log.Info("webhook CA bundle published", "name", p.Name)
		}
		if err == nil && !p.ready.Load() {
			if !sleep(settle) {
				return nil
			}
			p.ready.Store(true)
		}
		if err == nil && p.Dir != "" && time.Now().After(p.RenewAt) {
			if err := p.renew(ctx, func() bool { return sleep(settle) }); ctx.Err() != nil {
				return nil
			} else if err != nil {
				log.Error(err, "webhook certificate not renewed; trying again", "expires", p.RenewAt.Add(p.Validity/3))
			} else {
				log.Info("webhook certificate renewed", "next", p.RenewAt)
			}
		}
		if !sleep(wait) {
			return nil
		}
	}
}

// renew publishes the new CA first and serves the new certificate once the API
// servers trust it. The certificate watcher of the webhook server loads it.
func (p *CABundlePublisher) renew(ctx context.Context, settled func() bool) error {
	next, err := newCertificates(p.DNSNames, p.Validity)
	if err != nil {
		return err
	}
	if _, err := p.update(ctx, next.ca, nil); err != nil {
		return err
	}
	if !settled() {
		return ctx.Err()
	}
	if err := next.write(p.Dir); err != nil {
		return err
	}
	old := p.CABundle
	p.CABundle, p.RenewAt = next.ca, next.renewAt
	// The old certificate is served until the watcher notices the new files,
	// which it checks every 10 seconds at least.
	for range 2 {
		if !settled() {
			return ctx.Err()
		}
	}
	_, err = p.update(ctx, p.CABundle, old)
	return err
}

// withdraw removes the CA of a pod that stops.
func (p *CABundlePublisher) withdraw(log logr.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := p.update(ctx, nil, p.CABundle); err != nil && !apierrors.IsNotFound(err) {
		log.Info("CA not removed from the webhook configuration", "name", p.Name, "error", err.Error())
	}
}

// Publish makes sure that every webhook of the configuration trusts the CA.
func (p *CABundlePublisher) Publish(ctx context.Context) (bool, error) {
	return p.update(ctx, p.CABundle, nil)
}

func (p *CABundlePublisher) update(ctx context.Context, add, remove []byte) (changed bool, err error) {
	reader := p.Reader
	if reader == nil {
		reader = p.Client
	}
	err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		cfg := &admissionv1.MutatingWebhookConfiguration{}
		if err := reader.Get(ctx, client.ObjectKey{Name: p.Name}, cfg); err != nil {
			return err
		}
		changed = false
		for i := range cfg.Webhooks {
			old := cfg.Webhooks[i].ClientConfig.CABundle
			if merged := mergeCAs(old, add, remove, time.Now()); !bytes.Equal(old, merged) {
				cfg.Webhooks[i].ClientConfig.CABundle = merged
				changed = true
			}
		}
		if !changed {
			return nil
		}
		// The resource version makes this fail when another pod was faster.
		return p.Client.Update(ctx, cfg)
	})
	if err != nil {
		return false, fmt.Errorf("update %s: %w", p.Name, err)
	}
	return changed, nil
}

// mergeCAs returns the bundle with add and without remove, expired entries and
// the oldest beyond maxCAs. The order of the others stays, so that pods which
// agree on the content do not keep rewriting it.
func mergeCAs(bundle, add, remove []byte, now time.Time) []byte {
	drop, own := firstDER(remove), firstDER(add)
	type entry struct {
		der   []byte
		since time.Time
	}
	var keep []entry
	found := false
	for block, rest := pem.Decode(bundle); block != nil; block, rest = pem.Decode(rest) {
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || now.After(cert.NotAfter) || (drop != nil && bytes.Equal(block.Bytes, drop)) ||
			slices.ContainsFunc(keep, func(e entry) bool { return bytes.Equal(e.der, block.Bytes) }) {
			continue
		}
		found = found || bytes.Equal(block.Bytes, own)
		keep = append(keep, entry{block.Bytes, cert.NotBefore})
	}
	if own != nil && !found {
		keep = append(keep, entry{own, now})
	}
	for len(keep) > maxCAs {
		oldest := -1
		for i, e := range keep {
			if !bytes.Equal(e.der, own) && (oldest < 0 || e.since.Before(keep[oldest].since)) {
				oldest = i
			}
		}
		keep = slices.Delete(keep, oldest, oldest+1)
	}
	var out []byte
	for _, e := range keep {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: e.der})...)
	}
	return out
}

func firstDER(bundle []byte) []byte {
	if block, _ := pem.Decode(bundle); block != nil {
		return block.Bytes
	}
	return nil
}
