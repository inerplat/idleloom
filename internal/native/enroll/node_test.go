package enroll

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
)

func TestWriteNodeKubeconfigRequestsAKubeletClientIdentity(t *testing.T) {
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authority := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	authorityDER, err := x509.CreateCertificate(rand.Reader, authority, authority, &authorityKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	authorityPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authorityDER})
	expires := time.Now().Add(30 * time.Minute).Truncate(time.Second)

	client := fake.NewClientset()
	client.PrependReactor("update", "certificatesigningrequests", func(action clienttesting.Action) (bool, runtime.Object, error) {
		csr := action.(clienttesting.UpdateAction).GetObject().(*certificatesv1.CertificateSigningRequest).DeepCopy()
		if csr.Spec.SignerName != certificatesv1.KubeAPIServerClientKubeletSignerName {
			t.Fatalf("signer = %s", csr.Spec.SignerName)
		}
		if len(csr.Spec.Usages) != 2 || csr.Spec.Usages[1] != certificatesv1.UsageClientAuth {
			t.Fatalf("usages = %v", csr.Spec.Usages)
		}
		block, _ := pem.Decode(csr.Spec.Request)
		request, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if request.Subject.CommonName != "system:node:idleloom-mac-one" || len(request.Subject.Organization) != 1 || request.Subject.Organization[0] != "system:nodes" {
			t.Fatalf("CSR subject = %v", request.Subject)
		}
		signedDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(2), Subject: request.Subject,
			NotBefore: time.Now().Add(-time.Minute), NotAfter: expires,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}, authority, request.PublicKey, authorityKey)
		if err != nil {
			t.Fatal(err)
		}
		csr.Status.Certificate = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signedDER})
		gvr := schema.GroupVersionResource{Group: certificatesv1.GroupName, Version: "v1", Resource: "certificatesigningrequests"}
		if err := client.Tracker().Update(gvr, csr, ""); err != nil {
			t.Fatal(err)
		}
		return true, csr, nil
	})

	path := filepath.Join(t.TempDir(), "node.kubeconfig")
	got, err := WriteNodeKubeconfig(context.Background(), &rest.Config{Host: "https://203.0.113.10:6443", TLSClientConfig: rest.TLSClientConfig{CAData: authorityPEM}}, client, "mac-one", path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(expires) {
		t.Fatalf("expiry = %s, want %s", got, expires)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("kubeconfig mode = %v", info.Mode().Perm())
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		t.Fatal(err)
	}
	if config.Host != "https://203.0.113.10:6443" || len(config.CertData) == 0 || len(config.KeyData) == 0 || config.BearerToken != "" {
		t.Fatalf("kubeconfig must authenticate with the client certificate only: host=%s", config.Host)
	}
	remaining, err := client.CertificatesV1().CertificateSigningRequests().List(context.Background(), metav1.ListOptions{})
	if err != nil || len(remaining.Items) != 0 {
		t.Fatalf("the CSR must be removed after use: %v, %v", remaining.Items, err)
	}
}

func TestWriteNodeKubeconfigRefusesAnInsecureEndpoint(t *testing.T) {
	_, err := WriteNodeKubeconfig(context.Background(), &rest.Config{Host: "https://203.0.113.10:6443", TLSClientConfig: rest.TLSClientConfig{Insecure: true}}, fake.NewClientset(), "mac-one", filepath.Join(t.TempDir(), "node.kubeconfig"))
	if err == nil {
		t.Fatal("an insecure endpoint must be refused")
	}
}
