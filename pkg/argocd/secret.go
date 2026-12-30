package argocd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog"

	"github.com/projectsyn/lieutenant-api/pkg/api"
)

// CreateArgoSecret creates a new secret for Argo CD
func CreateArgoSecret(ctx context.Context, clientset kubernetes.Interface, namespace, password string) error {
	hashedPassword := fmt.Sprintf("%x", sha256.Sum256([]byte(password)))
	bcryptPassword, err := bcrypt.GenerateFromPassword([]byte(hashedPassword), bcrypt.DefaultCost)
	mtime := time.Now().Format(time.RFC3339)
	if err != nil {
		return err
	}
	hasOperatorSecret := true
	operatorSecret, err := clientset.CoreV1().Secrets(namespace).Get(ctx, argoClusterSecretName, metav1.GetOptions{})
	if err != nil && k8serr.IsNotFound(err) {
		hasOperatorSecret = false
	} else if err != nil {
		return err
	}
	if hasOperatorSecret {
		operatorSecret, err := ensureArgoCDOperatorSecret(ctx, clientset, hashedPassword, operatorSecret)
		if err != nil {
			return err
		}
		if err := resetArgoCDSecretWithOperator(ctx, clientset, operatorSecret); err != nil {
			return err
		}
		return nil
	}

	secret, err := clientset.CoreV1().Secrets(namespace).Get(ctx, argoSecretName, metav1.GetOptions{})
	if err != nil && !k8serr.IsNotFound(err) {
		return err
	}

	argoSecret := corev1ac.Secret(argoSecretName, namespace)
	infoMsg := "Created new Argo CD secret"
	secretApplyOpts := applyOpts
	if err == nil {
		currentPwHash := secret.Data["admin.password"]
		err = bcrypt.CompareHashAndPassword(currentPwHash, []byte(hashedPassword))
		if err == nil && bytes.Equal(secret.Data["steward.admin.passwordRaw"], []byte(hashedPassword)) {
			return nil
		}
		argoSecret, err = corev1ac.ExtractSecret(secret, fieldManager)
		if err != nil {
			return err
		}
		infoMsg = "Argo CD secret updated with new password"
		secretApplyOpts = metav1.ApplyOptions{
			FieldManager: fieldManager,
			// We need to force the update to ensure the password
			// gets updated in all cases with server-side apply
			Force: true,
		}
	}

	argoSecret.WithData(
		map[string][]byte{
			"admin.password":            bcryptPassword,
			"steward.admin.passwordRaw": []byte(hashedPassword),
			"admin.passwordMtime":       []byte(mtime),
		},
	)
	_, err = clientset.CoreV1().Secrets(namespace).Apply(ctx, argoSecret, secretApplyOpts)
	if err != nil {
		return err
	}
	klog.Info(infoMsg)
	return nil
}

func createRepoSecret(ctx context.Context, cluster *api.Cluster, clientset kubernetes.Interface, namespace string) error {
	if cluster == nil {
		return fmt.Errorf("no cluster passed to createRepoSecret")
	}
	if cluster.GitRepo == nil || cluster.GitRepo.Url == nil {
		return fmt.Errorf("no git repo information received from API for cluster '%s'", cluster.Id)
	}
	gitURL, err := url.Parse(*cluster.GitRepo.Url)
	if err != nil {
		return err
	}

	repoSecret := corev1ac.Secret(argoRepoSecretName, namespace)
	repoSecret.WithLabels(
		map[string]string{
			"argocd.argoproj.io/secret-type": "repository",
		},
	)
	repoSecret.WithData(
		map[string][]byte{
			"type": []byte("git"),
			"url":  []byte(gitURL.String()),
		},
	)

	_, err = clientset.CoreV1().Secrets(namespace).Apply(ctx, repoSecret, applyOpts)
	if err != nil {
		return err
	}
	klog.Infof("Created new Repo secret")

	// Patch credential secret to also map to the URL
	sshSecretObj, err := clientset.CoreV1().Secrets(namespace).Get(ctx, argoSSHSecretName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	sshSecret, err := corev1ac.ExtractSecret(sshSecretObj, fieldManager)
	if err != nil {
		return err
	}
	if sshSecret.Data == nil {
		sshSecret.Data = make(map[string][]byte)
	}
	sshSecret.Data["url"] = []byte(gitURL.String())

	_, err = clientset.CoreV1().Secrets(namespace).Apply(ctx, sshSecret, applyOpts)
	if err != nil {
		return err
	}

	klog.Infof("Updated SSH secret")
	return nil
}

// CreateSSHSecret creates a new SSH key if it doesn't exist already and returns the public key
func CreateSSHSecret(ctx context.Context, clientset kubernetes.Interface, namespace string) (string, error) {
	secret, err := clientset.CoreV1().Secrets(namespace).Get(ctx, argoSSHSecretName, metav1.GetOptions{})
	if err == nil {
		publicKey := secret.Data[argoSSHPublicKey]
		return string(publicKey), nil
	} else if !k8serr.IsNotFound(err) {
		return "", err
	}

	klog.Info("No SSH secret found, generate new key")

	publicKey, privateKey, err := generateSSHKey()
	if err != nil {
		return "", err
	}
	klog.Infof("Public key: %v", publicKey)
	sshSecret := corev1ac.Secret(argoSSHSecretName, namespace)
	sshSecret.WithLabels(
		map[string]string{
			"argocd.argoproj.io/secret-type": "repo-creds",
		},
	)
	sshSecret.WithData(
		map[string][]byte{
			argoSSHPrivateKey: []byte(privateKey),
			argoSSHPublicKey:  []byte(publicKey),
		},
	)

	_, err = clientset.CoreV1().Secrets(namespace).Apply(ctx, sshSecret, applyOpts)
	if err != nil {
		return publicKey, err
	}
	return publicKey, nil
}

func generateSSHKey() (string, string, error) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		return "", "", err
	}

	priv := x509.MarshalPKCS1PrivateKey(privateKey)

	pemPriv := &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: priv,
	}

	publicKey, err := extractPublicKey(privateKey)
	if err != nil {
		return "", "", err
	}

	return publicKey, string(pem.EncodeToMemory(pemPriv)), nil
}

func extractPublicKey(privateKey *rsa.PrivateKey) (string, error) {
	publicRsaKey, err := ssh.NewPublicKey(&privateKey.PublicKey)
	if err != nil {
		return "", err
	}
	pubKeyBytes := ssh.MarshalAuthorizedKey(publicRsaKey)

	return string(pubKeyBytes), nil
}

func ensureArgoCDOperatorSecret(ctx context.Context, clientset kubernetes.Interface, password string, operatorSecret *corev1.Secret) (*corev1.Secret, error) {
	currentPw := operatorSecret.Data["admin.password"]
	if bytes.Equal(currentPw, []byte(password)) {
		return operatorSecret, nil
	}
	operatorSecretApply, err := corev1ac.ExtractSecret(operatorSecret, fieldManager)
	if err != nil {
		return nil, err
	}
	operatorSecretApply.WithData(
		map[string][]byte{
			"admin.password":      []byte(password),
			"admin.passwordMtime": []byte(time.Now().Format(time.RFC3339)),
		},
	)
	operatorSecret, err = clientset.CoreV1().Secrets(operatorSecret.Namespace).Apply(ctx, operatorSecretApply, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	if err != nil {
		return nil, err
	}
	klog.Info("Argo CD Cluster secret updated with new password")

	return operatorSecret, nil
}

func resetArgoCDSecretWithOperator(ctx context.Context, clientset kubernetes.Interface, operatorSecret *corev1.Secret) error {
	var operatorModifiedTime time.Time
	if mt := operatorSecret.Data["admin.passwordMtime"]; len(mt) > 0 {
		pmt, err := time.Parse(time.RFC3339, string(mt))
		if err != nil {
			klog.Errorf("Failed to parse secret %q admin.passwordMtime: %v", operatorSecret.Name, err)
		} else {
			operatorModifiedTime = pmt
		}
	}
	if operatorModifiedTime.IsZero() {
		return nil
	}

	argoSecret, err := clientset.CoreV1().Secrets(operatorSecret.Namespace).Get(ctx, argoSecretName, metav1.GetOptions{})
	if err != nil {
		if k8serr.IsNotFound(err) {
			return nil
		}
		return err
	}
	var argoModifiedTime time.Time
	if mt := argoSecret.Data["admin.passwordMtime"]; len(mt) > 0 {
		pmt, err := time.Parse(time.RFC3339, string(mt))
		if err != nil {
			klog.Errorf("Failed to parse secret %q admin.passwordMtime: %v", argoSecret.Name, err)
		} else {
			argoModifiedTime = pmt
		}
	}
	if !operatorModifiedTime.After(argoModifiedTime) {
		return nil
	}

	klog.Infof("Operator secret modification time is after argocd secret modified time, reset needed. Operator: %s, Argo: %s", operatorModifiedTime, argoModifiedTime)
	if err := clientset.CoreV1().Secrets(operatorSecret.Namespace).Delete(ctx, argoSecretName, metav1.DeleteOptions{}); err != nil {
		return err
	}
	klog.Info("Secret reset, restarting pods")
	pods, err := clientset.CoreV1().Pods(operatorSecret.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	var podErrors []error
	for _, pod := range pods.Items {
		if strings.HasPrefix(pod.Name, "steward") {
			continue
		}
		if err := clientset.CoreV1().Pods(operatorSecret.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
			podErrors = append(podErrors, err)
		}
	}

	return errors.Join(podErrors...)
}
