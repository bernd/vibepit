package netproxy

import (
	"container/list"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

// The client names the hosts, so the cache is bounded.
const maxCachedLeaves = 128

type cachedLeaf struct {
	host string
	cert *tls.Certificate
}

// The embedder owns the CA. An instance only issues leaves from it, so a new
// instance presents certificates its client already trusts.
type inspectionCA struct {
	root *x509.Certificate
	key  crypto.Signer

	mu     sync.Mutex
	byHost map[string]*list.Element
	recent list.List // Front is most recently used.
}

func newInspectionCA(root *x509.Certificate, key crypto.Signer) (*inspectionCA, error) {
	if root == nil || key == nil {
		return nil, errors.New("inspection CA requires a certificate and its key")
	}
	if !root.BasicConstraintsValid || !root.IsCA || root.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, errors.New("inspection CA certificate cannot sign certificates")
	}
	public, ok := root.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !public.Equal(key.Public()) {
		return nil, errors.New("inspection CA key does not match its certificate")
	}
	return &inspectionCA{root: root, key: key, byHost: make(map[string]*list.Element)}, nil
}

// host comes from the admitted CONNECT authority, independently of client SNI.
func (ca *inspectionCA) certificate(host string) (*tls.Certificate, error) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	now := time.Now()
	if now.Before(ca.root.NotBefore) || !now.Before(ca.root.NotAfter) {
		return nil, errors.New("inspection CA is outside its validity period")
	}
	elem := ca.byHost[host]
	if elem != nil {
		entry := elem.Value.(cachedLeaf)
		end := entry.cert.Leaf.NotAfter
		// A leaf capped by the CA expiry cannot be renewed for longer.
		if !now.Before(entry.cert.Leaf.NotBefore) && (end.After(now.Add(5*time.Minute)) || end.Equal(ca.root.NotAfter)) {
			ca.recent.MoveToFront(elem)
			return entry.cert, nil
		}
	}
	cert, err := ca.issueLeaf(host, now)
	if err != nil {
		return nil, err
	}
	if elem != nil {
		ca.recent.Remove(elem)
	} else if ca.recent.Len() == maxCachedLeaves {
		evicted := ca.recent.Remove(ca.recent.Back()).(cachedLeaf)
		delete(ca.byHost, evicted.host)
	}
	ca.byHost[host] = ca.recent.PushFront(cachedLeaf{host, cert})
	return cert, nil
}

func (ca *inspectionCA) issueLeaf(host string, now time.Time) (*tls.Certificate, error) {
	// A day stays well under the validity limits browsers and operating
	// systems enforce on leaves.
	end := now.Add(24 * time.Hour)
	if end.After(ca.root.NotAfter) {
		end = ca.root.NotAfter
	}
	leaf := &x509.Certificate{
		NotBefore:   now,
		NotAfter:    end,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		leaf.IPAddresses = []net.IP{ip.AsSlice()}
	} else {
		leaf.DNSNames = []string{host}
	}
	// Many clients reject Ed25519 server certificates.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca.root, &key.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	leaf, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}
