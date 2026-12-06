package enroll

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"os"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// NodeName is the Kubernetes Node a host registers as. It is also the
// identity in the host's kubelet serving certificate.
func NodeName(hostID string) string {
	return "idleloom-" + hostID
}

// NodeUser is the Kubernetes user the host's node agent authenticates as.
func NodeUser(hostID string) string {
	return "system:node:" + NodeName(hostID)
}

// WriteNodeKubeconfig gives the host a kubelet's identity: a client
// certificate for system:node:NAME in the system:nodes group. The API server
// then holds it to what a kubelet may do. It can report its own Node and the
// Pods bound to it, and read only the ConfigMaps and Secrets those Pods
// reference, instead of anything a broader service account role would allow.
func WriteNodeKubeconfig(ctx context.Context, restConfig *rest.Config, client kubernetes.Interface, hostID, path string) (time.Time, error) {
	if restConfig == nil || client == nil || hostID == "" || path == "" {
		return time.Time{}, fmt.Errorf("the REST config, client, host ID, and path are required")
	}
	if restConfig.Host == "" || restConfig.Insecure {
		return time.Time{}, fmt.Errorf("a TLS Kubernetes API endpoint is required")
	}
	caData := restConfig.CAData
	if len(caData) == 0 && restConfig.CAFile != "" {
		var err error
		if caData, err = os.ReadFile(restConfig.CAFile); err != nil {
			return time.Time{}, fmt.Errorf("read cluster CA: %w", err)
		}
	}
	if len(caData) == 0 {
		return time.Time{}, fmt.Errorf("cluster CA data is required")
	}
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return time.Time{}, err
	}
	requestDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: NodeUser(hostID), Organization: []string{"system:nodes"}},
	}, privateKey)
	if err != nil {
		return time.Time{}, err
	}
	// No expiry is requested, so the cluster's signer decides how long a
	// kubelet credential lives, as it does for every other node.
	certificatePEM, err := requestCertificate(ctx, client, hostID, "node client", certificatesv1.CertificateSigningRequestSpec{
		Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: requestDER}),
		SignerName: certificatesv1.KubeAPIServerClientKubeletSignerName,
		Usages: []certificatesv1.KeyUsage{
			certificatesv1.UsageDigitalSignature,
			certificatesv1.UsageClientAuth,
		},
	})
	if err != nil {
		return time.Time{}, err
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return time.Time{}, err
	}
	privatePEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})
	if _, err := tls.X509KeyPair(certificatePEM, privatePEM); err != nil {
		return time.Time{}, fmt.Errorf("kubernetes-signed node client certificate does not match the generated key: %w", err)
	}
	block, _ := pem.Decode(certificatePEM)
	if block == nil {
		return time.Time{}, fmt.Errorf("kubernetes signer returned an invalid node client certificate")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, err
	}
	if certificate.Subject.CommonName != NodeUser(hostID) {
		return time.Time{}, fmt.Errorf("kubernetes signer issued a certificate for %q, not %q", certificate.Subject.CommonName, NodeUser(hostID))
	}
	config := clientcmdapi.NewConfig()
	config.Clusters["cluster"] = &clientcmdapi.Cluster{Server: restConfig.Host, CertificateAuthorityData: caData, TLSServerName: restConfig.ServerName}
	config.AuthInfos[NodeName(hostID)] = &clientcmdapi.AuthInfo{ClientCertificateData: certificatePEM, ClientKeyData: privatePEM}
	config.Contexts["node"] = &clientcmdapi.Context{Cluster: "cluster", AuthInfo: NodeName(hostID)}
	config.CurrentContext = "node"
	data, err := clientcmd.Write(*config)
	if err != nil {
		return time.Time{}, err
	}
	if err := writePrivate(path, data); err != nil {
		return time.Time{}, err
	}
	return certificate.NotAfter, nil
}
