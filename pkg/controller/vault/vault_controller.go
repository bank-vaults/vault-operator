// Copyright © 2019 Banzai Cloud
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

package vault

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	vaultv1alpha1 "github.com/bank-vaults/vault-operator/pkg/apis/vault/v1alpha1"
	bvtls "github.com/bank-vaults/vault-sdk/tls"
	"github.com/bank-vaults/vault-sdk/vault"
	"github.com/cisco-open/k8s-objectmatcher/patch"
	"github.com/hashicorp/go-multierror"
	"github.com/hashicorp/vault/api"
	"github.com/imdario/mergo"
	monitorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/siliconbrain/go-seqs/iter"
	"github.com/siliconbrain/go-seqs/seqs"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const defaultConfigFile = "vault-config.yml"
const backendTLSCAConfigMapSuffix = "-tls-ca"
const backendTLSCACertificateKey = "ca.crt"
const gatewayResourcesAnnotation = "vault.banzaicloud.com/gateway-resources"

var (
	log = logf.Log.WithName("controller_vault")

	configFileNames = []string{"vault-config.yml", "vault-config.yaml"}
)

// Add creates a new Vault Controller and adds it to the Manager. The Manager will set fields on the Controller
// and Start it when the Manager is Started.
func Add(mgr manager.Manager) error {
	reconciler, err := newReconciler(mgr)
	if err != nil {
		return err
	}
	return add(mgr, reconciler)
}

// newReconciler returns a new reconcile.Reconciler
func newReconciler(mgr manager.Manager) (reconcile.Reconciler, error) {
	nonNamespacedClient, err := client.New(mgr.GetConfig(), client.Options{})
	if err != nil {
		return nil, err
	}
	return &ReconcileVault{
		client:              mgr.GetClient(),
		apiReader:           mgr.GetAPIReader(),
		nonNamespacedClient: nonNamespacedClient,
		scheme:              mgr.GetScheme(),
		httpClient:          newHTTPClient(),
	}, nil
}

// add adds a new Controller to mgr with r as the reconcile.Reconciler
func add(mgr manager.Manager, r reconcile.Reconciler) error {
	// Create a new controller
	c, err := controller.New("vault-controller", mgr, controller.Options{Reconciler: r})
	if err != nil {
		return err
	}

	// Watch for changes to primary resource Vault
	err = c.Watch(source.Kind(mgr.GetCache(), &vaultv1alpha1.Vault{}, &handler.TypedEnqueueRequestForObject[*vaultv1alpha1.Vault]{}))
	if err != nil {
		return err
	}

	return nil
}

var _ reconcile.Reconciler = &ReconcileVault{}

// +kubebuilder:rbac:groups="",namespace=default,resources=secrets,verbs=*
// +kubebuilder:rbac:groups="",namespace=default,resources=pods,verbs=get;update;patch

// ReconcileVault reconciles a Vault object
type ReconcileVault struct {
	// client initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	client    client.Client
	apiReader client.Reader

	// nonNamespacedClient since the cache inside the client is namespaced,
	// we need to create another client which is not namespaced
	// TODO the cache should be restricted to Secrets only right now in this one if possible
	nonNamespacedClient client.Client

	scheme     *runtime.Scheme
	httpClient *http.Client
}

func (r *ReconcileVault) createOrUpdateObject(ctx context.Context, o client.Object) error {
	return createOrUpdateObjectWithClient(ctx, r.client, o)
}

func createOrUpdateObjectWithClient(ctx context.Context, c client.Client, o client.Object) error {
	return createOrUpdateObjectWithReader(ctx, c, c, o)
}

func createOrUpdateObjectWithReader(ctx context.Context, reader client.Reader, c client.Client, o client.Object) error {
	key := client.ObjectKeyFromObject(o)

	current := o.DeepCopyObject().(client.Object)

	err := reader.Get(ctx, key, current)
	return createOrUpdateObjectWithCurrent(ctx, c, o, current, err)
}

func createOrUpdateObjectWithCurrent(ctx context.Context, c client.Client, o, current client.Object, err error) error {
	if apierrors.IsNotFound(err) {
		err := patch.DefaultAnnotator.SetLastAppliedAnnotation(o)
		if err != nil {
			log.Error(err, "failed to annotate original object", "object", o)
		}
		return c.Create(ctx, o)
	} else if err == nil {
		// Handle special cases for update
		switch o.(type) {
		case *corev1.Service:
			currentSvc := current.(*corev1.Service)
			svc := o.(*corev1.Service)
			// Preserve the ClusterIP when updating the service
			svc.Spec.ClusterIP = currentSvc.Spec.ClusterIP
			// Preserve the annotation when updating the service, ensure any updated annotation is preserved
			for key, value := range currentSvc.Annotations {
				if _, present := svc.Annotations[key]; !present {
					svc.Annotations[key] = value
				}
			}

			if svc.Spec.Type == corev1.ServiceTypeNodePort || svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
				// Match node ports by name, the desired Service may have more or
				// fewer ports than the current one.
				nodePorts := make(map[string]int32, len(currentSvc.Spec.Ports))
				for _, p := range currentSvc.Spec.Ports {
					nodePorts[p.Name] = p.NodePort
				}
				for i := range svc.Spec.Ports {
					if nodePort, ok := nodePorts[svc.Spec.Ports[i].Name]; ok {
						svc.Spec.Ports[i].NodePort = nodePort
					}
				}
			}
		}

		result, err := patch.DefaultPatchMaker.Calculate(current, o, patch.IgnoreStatusFields())
		if err != nil {
			log.Error(err, "failed to calculate patch to match objects, moving on to update")
			// if there is an error with matching, we still want to update
			resourceVersion := current.(metav1.ObjectMetaAccessor).GetObjectMeta().GetResourceVersion()
			o.(metav1.ObjectMetaAccessor).GetObjectMeta().SetResourceVersion(resourceVersion)

			return c.Update(ctx, o)
		}

		if !result.IsEmpty() {
			log.V(1).Info(fmt.Sprintf("Resource update for object %s:%s", o.GetObjectKind(), o.(metav1.ObjectMetaAccessor).GetObjectMeta().GetName()),
				"patch", string(result.Patch),
				// "original", string(result.Original),
				// "modified", string(result.Modified),
				// "current", string(result.Current),
			)

			err := patch.DefaultAnnotator.SetLastAppliedAnnotation(o)
			if err != nil {
				log.Error(err, "failed to annotate modified object", "object", o)
			}

			resourceVersion := current.(metav1.ObjectMetaAccessor).GetObjectMeta().GetResourceVersion()
			o.(metav1.ObjectMetaAccessor).GetObjectMeta().SetResourceVersion(resourceVersion)

			return c.Update(ctx, o)
		}

		log.V(1).Info(fmt.Sprintf("Skipping update for object %s:%s", o.GetObjectKind(), o.(metav1.ObjectMetaAccessor).GetObjectMeta().GetName()))
	}

	return err
}

func (r *ReconcileVault) createOrUpdateOwnedObject(ctx context.Context, owner *vaultv1alpha1.Vault, o client.Object) error {
	current, err := r.getOwnedObject(ctx, owner, o)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return createOrUpdateObjectWithCurrent(ctx, r.client, o, current, err)
}

func (r *ReconcileVault) getOwnedObject(ctx context.Context, owner *vaultv1alpha1.Vault, o client.Object) (client.Object, error) {
	if err := controllerutil.SetControllerReference(owner, o, r.scheme); err != nil {
		return nil, err
	}

	current := o.DeepCopyObject().(client.Object)
	err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(o), current)
	if err == nil && !metav1.IsControlledBy(current, owner) {
		return nil, fmt.Errorf("refusing to update existing %T %s because it is not owned by Vault %s/%s", o, client.ObjectKeyFromObject(o), owner.Namespace, owner.Name)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to check ownership of %T: %w", o, err)
	}

	return current, err
}

// Check if secret match the labels or annotations selectors
// If any of the Labels selector OR Annotation Selector match it will return true
func secretMatchLabelsOrAnnotations(s corev1.Secret, labelsSelectors []map[string]string, annotationsSelectors []map[string]string) bool {
	sm := s.ObjectMeta
	log.V(1).Info(fmt.Sprintf("External Secrets Watcher: Checking labels and annotations for secret:  %s/%s", sm.GetNamespace(), sm.GetName()))

	// Secret Labels
	ol := sm.GetLabels()
	// Iterate over labels selectors []map[string]string
	for _, l := range labelsSelectors {
		log.V(1).Info(fmt.Sprintf("External Secrets Watcher: Checking for labels selector: %v", l))
		if labels.SelectorFromSet(l).Matches(labels.Set(ol)) {
			log.V(1).Info(fmt.Sprintf("External Secrets Watcher: Secret %s/%s matched label selector: %v", sm.GetNamespace(), sm.GetName(), l))
			log.V(1).Info(fmt.Sprintf("External Secrets Watcher: adding Secret %s/%s to watch list", sm.GetNamespace(), sm.GetName()))
			return true
		}
	}

	// Secret Annotations
	oa := sm.GetAnnotations()
	// Iterate over annotations selectors []map[string]string
	for _, a := range annotationsSelectors {
		log.V(1).Info(fmt.Sprintf("External Secrets Watcher: Checking for annotation selector: %v", a))
		if labels.SelectorFromSet(a).Matches(labels.Set(oa)) {
			log.V(1).Info(fmt.Sprintf("External Secrets Watcher: Secret %s/%s matched annotation selector: %v", sm.GetNamespace(), sm.GetName(), a))
			log.V(1).Info(fmt.Sprintf("External Secrets Watcher: adding Secret %s/%s to watch list", sm.GetNamespace(), sm.GetName()))
			return true
		}
	}

	return false
}

// Reconcile reads that state of the cluster for a Vault object and makes changes based on the state read
// and what is in the Vault.Spec
// Note:
// The Controller will requeue the Request to be processed again if the returned error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.
func (r *ReconcileVault) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	reqLogger := log.WithValues("Request.Namespace", request.Namespace, "Request.Name", request.Name)
	reqLogger.Info("Reconciling Vault")

	// Fetch the Vault instance
	v := &vaultv1alpha1.Vault{}
	err := r.client.Get(ctx, request.NamespacedName, v)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return reconcile.Result{}, err
	}
	if v.DeletionTimestamp != nil && !v.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}
	err = r.handleStorageConfiguration(ctx, v)
	if err != nil {
		return reconcile.Result{RequeueAfter: 5 * time.Second}, err
	}

	// Create the service if it doesn't exist
	service := serviceForVault(v)
	// Set Vault instance as the owner and controller
	if err := controllerutil.SetControllerReference(v, service, r.scheme); err != nil {
		return reconcile.Result{}, err
	}
	err = r.createOrUpdateObject(ctx, service)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to create/update service: %v", err)
	}

	// If we are using a LoadBalancer let the cloud-provider code fill in the hostname or IP of it,
	// so we have a more stable certificate generation process.
	if service.Spec.Type == corev1.ServiceTypeLoadBalancer && !v.Spec.IsTLSDisabled() && v.Spec.ExistingTLSSecretName == "" {
		key := client.ObjectKeyFromObject(service)

		err = r.client.Get(ctx, key, service)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to get Vault LB service: %v", err)
		}

		if len(loadBalancerIngressPoints(service)) == 0 {
			reqLogger.Info("The Vault LB Service has no Ingress points yet, waiting 5 seconds...")
			return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}

	// Create the service if it doesn't exist
	// NOTE: currently this is not used, but should be here once we implement support for Client Forwarding as well.
	// Currently, request forwarding works only.
	services := perInstanceServicesForVault(v)
	for _, ser := range services {
		// Set Vault instance as the owner and controller
		if err := controllerutil.SetControllerReference(v, ser, r.scheme); err != nil {
			return reconcile.Result{}, err
		}
		err = r.createOrUpdateObject(ctx, ser)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to create/update per instance service: %v", err)
		}
	}

	tlsExpiration := time.Time{}
	var tlsCACertificate []byte
	if !v.Spec.IsTLSDisabled() {
		// Check if we have an existing TLS Secret for Vault
		secretName := v.Name + "-tls"
		if v.Spec.ExistingTLSSecretName != "" {
			secretName = v.Spec.ExistingTLSSecretName
		}
		sec := &corev1.Secret{}
		// Get tls secret
		err := r.client.Get(ctx, types.NamespacedName{
			Namespace: v.Namespace,
			Name:      secretName,
		}, sec)
		if apierrors.IsNotFound(err) && v.Spec.ExistingTLSSecretName == "" {
			// If tls secret doesn't exist generate tls
			tlsExpiration, err = populateTLSSecret(v, service, sec)
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("failed to fabricate secret for vault: %v", err)
			}
		} else if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to get tls secret for vault: %v", err)
		} else if v.Spec.ExistingTLSSecretName == "" && len(sec.Data) > 0 {
			// If tls secret exists check expiration date and if hosts have changed
			certificate, err := bvtls.PEMToCertificate(sec.Data["server.crt"])
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("failed to get certificate from secret: %v", err)
			}

			tlsExpiration = certificate.NotAfter
			tlsHostsChanged := certHostsAndIPsChanged(v, service, certificate)

			// Check if the ca.crt expiration date is closer than the server.crt expiration
			if caData := sec.Data["ca.crt"]; len(caData) != 0 {
				caCertificate, err := bvtls.PEMToCertificate(caData)
				if err != nil {
					return reconcile.Result{}, fmt.Errorf("failed to get CA certificate from secret: %v", err)
				}
				if caCertificate.NotAfter.Before(tlsExpiration) {
					tlsExpiration = caCertificate.NotAfter
				}
			}

			// Do we need to regenerate the TLS certificate and possibly even the CA?
			if time.Until(tlsExpiration) < v.Spec.GetTLSExpiryThreshold() {
				// Generate new TLS server certificate if expiration date is too close
				reqLogger.Info("cert expiration date too close", "date", tlsExpiration.UTC().Format(time.RFC3339))
				tlsExpiration, err = populateTLSSecret(v, service, sec)
			} else if tlsHostsChanged {
				// Generate new TLS server certificate if the TLS hosts have changed
				reqLogger.Info("TLS server hosts have changed")
				tlsExpiration, err = populateTLSSecret(v, service, sec)
			}
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("failed to fabricate secret for vault: %v", err)
			}
		}

		// Set Vault instance as the owner and controller
		if v.Spec.ExistingTLSSecretName == "" {
			if err := controllerutil.SetControllerReference(v, sec, r.scheme); err != nil {
				return reconcile.Result{}, err
			}
			err = r.createOrUpdateObject(ctx, sec)
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("failed to create secret for vault: %v", err)
			}
		}
		if caCertificate := sec.StringData[backendTLSCACertificateKey]; caCertificate != "" {
			tlsCACertificate = []byte(caCertificate)
		} else if caCertificate := sec.Data[backendTLSCACertificateKey]; len(caCertificate) > 0 {
			tlsCACertificate = append([]byte(nil), caCertificate...)
		}

		// Distribute the CA certificate to every namespace defined
		if len(v.Spec.CANamespaces) > 0 {
			err = r.distributeCACertificate(ctx, v, client.ObjectKey{Name: sec.Name, Namespace: sec.Namespace})
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("failed to distribute CA secret for vault: %v", err)
			}
		}
	}

	if v.Spec.IsFluentDEnabled() {
		cm := configMapForFluentD(v)

		// Set Vault instance as the owner and controller
		if err := controllerutil.SetControllerReference(v, cm, r.scheme); err != nil {
			return reconcile.Result{}, err
		}

		err = r.createOrUpdateObject(ctx, cm)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to create/update fluentd configmap: %v", err)
		}
	}

	if !v.Spec.IsStatsDDisabled() {
		// Create the configmap if it doesn't exist
		cm := configMapForStatsD(v)

		// Set Vault instance as the owner and controller
		if err := controllerutil.SetControllerReference(v, cm, r.scheme); err != nil {
			return reconcile.Result{}, err
		}

		err = r.createOrUpdateObject(ctx, cm)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to create/update statsd configmap: %v", err)
		}
	}

	// Manage annotation for external secrets to watch and trigger restart of StatefulSet
	externalSecretsToWatchLabelsSelector := v.Spec.GetWatchedSecretsLabels()
	externalSecretsToWatchAnnotationsSelector := v.Spec.GetWatchedSecretsAnnotations()
	externalSecretsToWatchItems := []corev1.Secret{}

	if len(externalSecretsToWatchLabelsSelector) != 0 || len(externalSecretsToWatchAnnotationsSelector) != 0 {
		externalSecretsInNamespace := corev1.SecretList{}
		// Get all Secrets for the Vault CRD Namespace
		externalSecretsInNamespaceFilter := client.ListOptions{
			Namespace: v.Namespace,
		}

		if err = r.client.List(ctx, &externalSecretsInNamespace, &externalSecretsInNamespaceFilter); err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to list secrets in the CRD namespace: %v", err)
		}

		for _, secret := range externalSecretsInNamespace.Items {
			if secretMatchLabelsOrAnnotations(secret, externalSecretsToWatchLabelsSelector, externalSecretsToWatchAnnotationsSelector) {
				externalSecretsToWatchItems = append(externalSecretsToWatchItems, secret)
			}
		}
	}

	rawConfigSecret, rawConfigSum, err := secretForRawVaultConfig(v)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to fabricate Secret: %v", err)
	}

	// Set Vault instance as the owner and controller
	if err := controllerutil.SetControllerReference(v, rawConfigSecret, r.scheme); err != nil {
		return reconcile.Result{}, err
	}

	err = r.createOrUpdateObject(ctx, rawConfigSecret)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to create/update Secret: %v", err)
	}

	// Create the StatefulSet if it doesn't exist
	restartAnnotations := map[string]string{}
	restartAnnotations["vault.banzaicloud.io/tls-expiration-date"] = tlsExpiration.UTC().Format(time.RFC3339)
	restartAnnotations["vault.banzaicloud.io/vault-config"] = rawConfigSum
	statefulSet, err := statefulSetForVault(v, externalSecretsToWatchItems, restartAnnotations, service)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to fabricate StatefulSet: %v", err)
	}

	// Set Vault instance as the owner and controller
	if err := controllerutil.SetControllerReference(v, statefulSet, r.scheme); err != nil {
		return reconcile.Result{}, err
	}

	err = r.createOrUpdateObject(ctx, statefulSet)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to create/update StatefulSet: %v", err)
	}

	if v.Spec.ServiceMonitorEnabled {
		// Create the ServiceMonitor if it doesn't exist
		serviceMonitor := serviceMonitorForVault(v)
		// Set Vault instance as the owner and controller
		if err := controllerutil.SetControllerReference(v, serviceMonitor, r.scheme); err != nil {
			return reconcile.Result{}, err
		}
		err = r.createOrUpdateObject(ctx, serviceMonitor)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to create/update serviceMonitor: %v", err)
		}
	}

	// Create configurer if there is any external config
	if len(v.Spec.ExternalConfig.Raw) != 0 {
		err := r.deployConfigurer(ctx, v, restartAnnotations)
		if err != nil {
			return reconcile.Result{}, err
		}
	}

	// Create ingress if specified
	if ingress := ingressForVault(v); ingress != nil {
		// Set Vault instance as the owner and controller
		if err := controllerutil.SetControllerReference(v, ingress, r.scheme); err != nil {
			return reconcile.Result{}, err
		}

		err = r.createOrUpdateObject(ctx, ingress)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to create/update ingress: %v", err)
		}
	}

	if err := r.reconcileGatewayResources(ctx, v, tlsCACertificate); err != nil {
		return reconcile.Result{}, err
	}

	// Update the Vault status with the pod names
	podList := podList()
	labelSelector := labels.SelectorFromSet(v.LabelsForVault())
	listOps := &client.ListOptions{
		LabelSelector: labelSelector,
		Namespace:     v.Namespace,
	}
	err = r.client.List(ctx, podList, listOps)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to list pods: %v", err)
	}
	podNames := getPodNames(podList.Items)

	var leader string
	var statusError string
	for i := 0; i < int(v.Spec.Size); i++ {
		tmpClient, err := vault.NewInsecureRawClient()
		if err != nil {
			return reconcile.Result{}, err
		}

		podName := fmt.Sprintf("%s-%d", v.Name, i)
		err = tmpClient.SetAddress(fmt.Sprintf("%s://%s.%s:8200", strings.ToLower(string(getVaultURIScheme(v))), podName, v.Namespace))
		if err != nil {
			return reconcile.Result{}, err
		}

		health, err := tmpClient.Sys().Health()
		if err != nil {
			statusError = err.Error()
			break
		} else if !health.Standby {
			leader = podName
		}
	}

	// Fetch the Vault instance again to minimize the possibility of updating a stale object
	// see https://github.com/bank-vaults/vault-operator/issues/364
	v = &vaultv1alpha1.Vault{}
	err = r.client.Get(ctx, request.NamespacedName, v)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return reconcile.Result{}, err
	}

	conditionStatus := corev1.ConditionFalse
	if leader != "" && statusError == "" {
		conditionStatus = corev1.ConditionTrue
	}

	if !reflect.DeepEqual(podNames, v.Status.Nodes) || !reflect.DeepEqual(leader, v.Status.Leader) || len(v.Status.Conditions) == 0 ||
		v.Status.Conditions[0].Status != conditionStatus || v.Status.Conditions[0].Error != statusError {
		v.Status.Nodes = podNames
		v.Status.Leader = leader
		v.Status.Conditions = []corev1.ComponentCondition{{
			Type:   corev1.ComponentHealthy,
			Status: conditionStatus,
			Error:  statusError,
		}}
		log.V(1).Info("Updating vault status", "status", v.Status, "resourceVersion", v.ResourceVersion)
		err := r.client.Update(ctx, v)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to update vault status: %v", err)
		}
	}

	return reconcile.Result{}, nil
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		},
	}
}

func secretForRawVaultConfig(v *vaultv1alpha1.Vault) (*corev1.Secret, string, error) {
	configJSON, err := v.ConfigJSON()
	if err != nil {
		return nil, "", err
	}

	secret := corev1.Secret{
		Name:      v.Name + "-raw-config",
		Namespace: v.Namespace,
		Labels:    v.LabelsForVault(),
		Data: map[string][]byte{
			"vault-config.json": configJSON,
		}}

	return &secret, fmt.Sprintf("%x", sha256.Sum256(configJSON)), nil
}

func serviceForVault(v *vaultv1alpha1.Vault) *corev1.Service {
	ls := v.LabelsForVault()
	// label to differentiate per-instance service and global service via label selection
	ls["global_service"] = "true"

	selectorLs := v.LabelsForVault()
	// add the service_registration label
	if v.Spec.ServiceRegistrationEnabled {
		selectorLs["vault-active"] = "true"
	}

	servicePorts, _ := getServicePorts(v)

	annotations := withVaultAnnotations(v, getCommonAnnotations(v, map[string]string{}))

	// On GKE we need to specify the backend protocol on the service if TLS is enabled
	if ingress := v.GetIngress(); ingress != nil && !v.Spec.IsTLSDisabled() {
		annotations["cloud.google.com/app-protocols"] = fmt.Sprintf("{\"%s\":\"HTTPS\"}", v.Spec.GetAPIPortName())
	}

	servicePorts = append(servicePorts, corev1.ServicePort{Name: "metrics", Port: 9091})
	servicePorts = append(servicePorts, corev1.ServicePort{Name: "statsd", Port: 9102})
	for _, p := range v.Spec.ExtraServicePorts {
		if clash := slices.IndexFunc(servicePorts, func(sp corev1.ServicePort) bool {
			return sp.Name == p.Name || sp.Port == p.Port
		}); clash >= 0 {
			log.Info("skipping extra service port, it clashes with an existing port", "vault", v.Name, "port", p.Name, "existing", servicePorts[clash].Name)
			continue
		}
		servicePorts = append(servicePorts, corev1.ServicePort{
			Name:       p.Name,
			Port:       p.Port,
			TargetPort: intstr.FromString(p.TargetPort),
		})
	}
	service := &corev1.Service{
		Name:        v.Name,
		Namespace:   v.Namespace,
		Annotations: annotations,
		Labels:      withVaultLabels(v, ls),
		Spec: corev1.ServiceSpec{
			Type:     serviceType(v),
			Selector: selectorLs,
			Ports:    servicePorts,
			// Optional setting for requesting specific load balancer ip addresses.
			LoadBalancerIP: v.Spec.LoadBalancerIP,
			// In case of multi-cluster deployments we need to publish the port
			// before being considered ready, otherwise the LoadBalancer won't
			// be able to direct traffic from the leader to the joining instance.
			PublishNotReadyAddresses: v.Spec.IsRaftBootstrapFollower(),
		},
	}
	return service
}

func serviceMonitorForVault(v *vaultv1alpha1.Vault) *monitorv1.ServiceMonitor {
	ls := v.LabelsForVault()
	serviceMonitor := &monitorv1.ServiceMonitor{
		Name:      v.Name,
		Namespace: v.Namespace,
		Labels:    ls,
		Spec: monitorv1.ServiceMonitorSpec{
			JobLabel: "vault_cr",
			Selector: metav1.LabelSelector{
				MatchLabels: ls,
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      appsv1.StatefulSetPodNameLabel,
						Operator: metav1.LabelSelectorOpExists,
					},
				},
			},
			NamespaceSelector: monitorv1.NamespaceSelector{
				MatchNames: []string{v.Namespace},
			},
		},
	}

	vaultVersionWithPrometheus := semver.MustParse("1.1.0")
	version, err := v.Spec.GetVersion()
	if err == nil && !version.LessThan(vaultVersionWithPrometheus) {
		endpoint := monitorv1.Endpoint{
			Interval: "30s",
			Port:     v.Spec.GetAPIPortName(),
			Scheme:   new(monitorv1.Scheme(strings.ToLower(string(getVaultURIScheme(v))))),
			Params:   map[string][]string{"format": {"prometheus"}},
			Path:     "/v1/sys/metrics",
			TLSConfig: &monitorv1.TLSConfig{
				InsecureSkipVerify: new(true),
			},
		}
		if !v.Spec.IsTelemetryUnauthenticated() {
			endpoint.BearerTokenFile = fmt.Sprintf("/etc/prometheus/config_out/.%s-token", v.Name) //nolint:staticcheck
		}
		serviceMonitor.Spec.Endpoints = []monitorv1.Endpoint{endpoint}
	} else {
		serviceMonitor.Spec.Endpoints = []monitorv1.Endpoint{{
			Interval: "30s",
			Port:     "prometheus",
		}}
	}

	return serviceMonitor
}

func getServicePorts(v *vaultv1alpha1.Vault) ([]corev1.ServicePort, []corev1.ContainerPort) {
	var servicePorts []corev1.ServicePort
	var containerPorts []corev1.ContainerPort

	if len(v.Spec.ServicePorts) == 0 {
		return []corev1.ServicePort{
				{
					Name: v.Spec.GetAPIPortName(),
					Port: 8200,
				},
				{
					Name: "cluster-port",
					Port: 8201,
				},
			}, []corev1.ContainerPort{
				{
					Name:          v.Spec.GetAPIPortName(),
					ContainerPort: 8200,
				},
				{
					Name:          "cluster-port",
					ContainerPort: 8201,
				},
			}
	}

	for k, i := range v.Spec.ServicePorts {
		servicePort := corev1.ServicePort{
			Name: k,
			Port: i,
		}
		servicePorts = append(servicePorts, servicePort)

		containerPort := corev1.ContainerPort{
			ContainerPort: i,
			Name:          k,
		}
		containerPorts = append(containerPorts, containerPort)
	}

	sort.Slice(servicePorts, func(i, j int) bool { return servicePorts[i].Name < servicePorts[j].Name })
	sort.Slice(containerPorts, func(i, j int) bool { return containerPorts[i].Name < containerPorts[j].Name })

	return servicePorts, containerPorts
}

func perInstanceVaultServiceName(svc string, i int) string {
	return fmt.Sprintf("%s-%d", svc, i)
}

func perInstanceServicesForVault(v *vaultv1alpha1.Vault) []*corev1.Service {
	var services []*corev1.Service
	servicePorts, _ := getServicePorts(v)
	servicePorts = append(servicePorts, corev1.ServicePort{Name: "metrics", Port: 9091})

	for i := 0; i < int(v.Spec.Size); i++ {
		podName := perInstanceVaultServiceName(v.Name, i)

		ls := v.LabelsForVault()
		ls[appsv1.StatefulSetPodNameLabel] = podName

		service := &corev1.Service{
			Name:        podName,
			Namespace:   v.Namespace,
			Annotations: withVaultAnnotations(v, getCommonAnnotations(v, map[string]string{})),
			Labels:      withVaultLabels(v, ls),
			Spec: corev1.ServiceSpec{
				Type:                     corev1.ServiceTypeClusterIP,
				Selector:                 ls,
				Ports:                    servicePorts,
				PublishNotReadyAddresses: true,
			},
		}

		services = append(services, service)
	}

	return services
}

func serviceForVaultConfigurer(v *vaultv1alpha1.Vault) *corev1.Service {
	var servicePorts []corev1.ServicePort

	ls := v.LabelsForVaultConfigurer()
	servicePorts = append(servicePorts, corev1.ServicePort{Name: "metrics", Port: 9091})

	serviceName := fmt.Sprintf("%s-configurer", v.Name)

	service := &corev1.Service{
		Name:        serviceName,
		Namespace:   v.Namespace,
		Annotations: withVaultConfigurerAnnotations(v, map[string]string{}),
		Labels:      withVaultConfigurerLabels(v, ls),
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: ls,
			Ports:    servicePorts,
		},
	}
	return service
}

func ingressForVault(v *vaultv1alpha1.Vault) *netv1.Ingress {
	if ingress := v.GetIngress(); ingress != nil {
		return &netv1.Ingress{
			Name:        v.Name,
			Namespace:   v.Namespace,
			Annotations: ingress.Annotations,
			Labels:      v.LabelsForVault(),
			Spec:        ingress.Spec,
		}
	}
	return nil
}

func httpRouteForVault(v *vaultv1alpha1.Vault) *gatewayv1.HTTPRoute {
	if httpRoute := v.GetHTTPRoute(); httpRoute != nil {
		return &gatewayv1.HTTPRoute{
			Name:        v.Name,
			Namespace:   v.Namespace,
			Labels:      v.LabelsForVault(),
			Annotations: httpRoute.Annotations,
			Spec:        httpRoute.Spec,
		}
	}
	return nil
}

func (r *ReconcileVault) reconcileGatewayResources(ctx context.Context, v *vaultv1alpha1.Vault, caCertificate []byte) error {
	if v.Spec.HTTPRoute != nil {
		if v.Annotations[gatewayResourcesAnnotation] != "true" {
			if err := r.patchGatewayResourcesAnnotation(ctx, v, true); err != nil {
				return fmt.Errorf("failed to add Gateway resource marker: %w", err)
			}
		}

		if err := r.reconcileHTTPRoute(ctx, v); err != nil {
			return err
		}
		return r.reconcileBackendTLSPolicy(ctx, v, caCertificate)
	}

	if v.Annotations[gatewayResourcesAnnotation] != "true" {
		return nil
	}
	if err := r.reconcileHTTPRoute(ctx, v); err != nil {
		return err
	}
	if err := r.reconcileBackendTLSPolicy(ctx, v, nil); err != nil {
		return err
	}
	return r.patchGatewayResourcesAnnotation(ctx, v, false)
}

func (r *ReconcileVault) patchGatewayResourcesAnnotation(ctx context.Context, v *vaultv1alpha1.Vault, enabled bool) error {
	base := v.DeepCopy()
	if enabled {
		if v.Annotations == nil {
			v.Annotations = map[string]string{}
		}
		v.Annotations[gatewayResourcesAnnotation] = "true"
	} else {
		delete(v.Annotations, gatewayResourcesAnnotation)
		if len(v.Annotations) == 0 {
			v.Annotations = nil
		}
	}
	return r.client.Patch(ctx, v, client.MergeFrom(base))
}

func (r *ReconcileVault) reconcileHTTPRoute(ctx context.Context, v *vaultv1alpha1.Vault) error {
	httpRoute := httpRouteForVault(v)
	if httpRoute == nil {
		existingHTTPRoute := &gatewayv1.HTTPRoute{}
		err := r.apiReader.Get(ctx, types.NamespacedName{Name: v.Name, Namespace: v.Namespace}, existingHTTPRoute)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		if apierrors.IsForbidden(err) {
			log.V(1).Info("skipping HTTPRoute cleanup: forbidden", "vault", client.ObjectKeyFromObject(v))
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to get HTTPRoute for cleanup: %w", err)
		}
		if !metav1.IsControlledBy(existingHTTPRoute, v) {
			return nil
		}
		if err := r.client.Delete(ctx, existingHTTPRoute); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete HTTPRoute: %w", err)
		}
		return nil
	}

	current, err := r.getOwnedObject(ctx, v, httpRoute)
	if meta.IsNoMatchError(err) {
		log.Info("skipping HTTPRoute reconciliation because its Gateway API CRD is not installed", "vault", client.ObjectKeyFromObject(v))
		return nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err := createOrUpdateObjectWithCurrent(ctx, r.client, httpRoute, current, err); meta.IsNoMatchError(err) {
		log.Info("skipping HTTPRoute reconciliation because its Gateway API CRD is not installed", "vault", client.ObjectKeyFromObject(v))
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to create/update HTTPRoute: %w", err)
	}
	return nil
}

func (r *ReconcileVault) reconcileBackendTLSPolicy(ctx context.Context, v *vaultv1alpha1.Vault, caCertificate []byte) error {
	policyKey := types.NamespacedName{Name: v.Name, Namespace: v.Namespace}
	configMapKey := types.NamespacedName{Name: v.Name + backendTLSCAConfigMapSuffix, Namespace: v.Namespace}

	if v.Spec.HTTPRoute == nil || v.Spec.IsTLSDisabled() {
		canDeleteConfigMap, err := r.deleteOwnedObject(ctx, v, &gatewayv1.BackendTLSPolicy{}, policyKey)
		if err != nil || !canDeleteConfigMap {
			return err
		}
		_, err = r.deleteOwnedObject(ctx, v, &corev1.ConfigMap{}, configMapKey)
		return err
	}

	if len(caCertificate) == 0 {
		return fmt.Errorf("cannot configure HTTPRoute backend TLS: Vault CA certificate %q is empty", backendTLSCACertificateKey)
	}

	group := gatewayv1.Group("")
	serviceKind := gatewayv1.Kind("Service")
	configMapKind := gatewayv1.Kind("ConfigMap")
	sectionName := gatewayv1.SectionName(v.Spec.GetAPIPortName())
	hostname := gatewayv1.PreciseHostname(v.Name + "." + v.Namespace + ".svc.cluster.local")
	serviceTarget := gatewayv1.LocalPolicyTargetReference{
		Group: group,
		Kind:  serviceKind,
		Name:  gatewayv1.ObjectName(v.Name),
	}
	backendTLSPolicy := &gatewayv1.BackendTLSPolicy{
		Name:      v.Name,
		Namespace: v.Namespace,
		Labels:    v.LabelsForVault(),
		Spec: gatewayv1.BackendTLSPolicySpec{
			TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: serviceTarget,
				SectionName:                &sectionName,
			}},
			Validation: gatewayv1.BackendTLSPolicyValidation{
				CACertificateRefs: []gatewayv1.LocalObjectReference{{
					Group: group,
					Kind:  configMapKind,
					Name:  gatewayv1.ObjectName(configMapKey.Name),
				}},
				Hostname: hostname,
			},
		},
	}
	policyCurrent, policyErr := r.getOwnedObject(ctx, v, backendTLSPolicy)
	if meta.IsNoMatchError(policyErr) {
		log.Info("skipping BackendTLSPolicy reconciliation because its Gateway API CRD is not installed; HTTPRoute backend TLS may fail", "vault", client.ObjectKeyFromObject(v))
		return nil
	}
	if policyErr != nil && !apierrors.IsNotFound(policyErr) {
		return fmt.Errorf("failed to prepare BackendTLSPolicy: %w", policyErr)
	}

	caConfigMap := &corev1.ConfigMap{
		Name:      configMapKey.Name,
		Namespace: v.Namespace,
		Labels:    v.LabelsForVault(),
		Data:      map[string]string{backendTLSCACertificateKey: string(caCertificate)},
	}
	if err := r.createOrUpdateOwnedObject(ctx, v, caConfigMap); err != nil {
		return fmt.Errorf("failed to create/update Vault TLS CA ConfigMap: %w", err)
	}

	if err := createOrUpdateObjectWithCurrent(ctx, r.client, backendTLSPolicy, policyCurrent, policyErr); meta.IsNoMatchError(err) {
		if _, cleanupErr := r.deleteOwnedObject(ctx, v, &corev1.ConfigMap{}, configMapKey); cleanupErr != nil {
			return cleanupErr
		}
		log.Info("skipping BackendTLSPolicy reconciliation because its Gateway API CRD is not installed; HTTPRoute backend TLS may fail", "vault", client.ObjectKeyFromObject(v))
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to create/update BackendTLSPolicy: %w", err)
	}
	return nil
}

func (r *ReconcileVault) deleteOwnedObject(ctx context.Context, owner *vaultv1alpha1.Vault, object client.Object, key types.NamespacedName) (bool, error) {
	err := r.apiReader.Get(ctx, key, object)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return true, nil
	}
	if apierrors.IsForbidden(err) {
		log.V(1).Info("skipping cleanup of optional Gateway API resource: forbidden", "object", key)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get %T for cleanup: %w", object, err)
	}
	if !metav1.IsControlledBy(object, owner) {
		return false, nil
	}
	if err := r.client.Delete(ctx, object); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("failed to delete %T: %w", object, err)
	}
	return true, nil
}

func serviceType(v *vaultv1alpha1.Vault) corev1.ServiceType {
	switch v.Spec.ServiceType {
	case string(corev1.ServiceTypeClusterIP):
		return corev1.ServiceTypeClusterIP
	case string(corev1.ServiceTypeNodePort):
		return corev1.ServiceTypeNodePort
	case string(corev1.ServiceTypeLoadBalancer):
		return corev1.ServiceTypeLoadBalancer
	case string(corev1.ServiceTypeExternalName):
		return corev1.ServiceTypeExternalName
	default:
		return corev1.ServiceTypeClusterIP
	}
}

func deploymentForConfigurer(v *vaultv1alpha1.Vault, configmaps corev1.ConfigMapList, secrets corev1.SecretList, tlsAnnotations map[string]string) (*appsv1.Deployment, error) {
	ls := v.LabelsForVaultConfigurer()

	volumes := []corev1.Volume{}
	volumeMounts := []corev1.VolumeMount{}
	configArgs := []string{}

	sort.Slice(configmaps.Items, func(i, j int) bool { return configmaps.Items[i].Name < configmaps.Items[j].Name })
	sort.Slice(secrets.Items, func(i, j int) bool { return secrets.Items[i].Name < secrets.Items[j].Name })

	for _, cm := range configmaps.Items {
		for _, fileName := range configFileNames {
			if _, ok := cm.Data[fileName]; ok {
				volumes = append(volumes, corev1.Volume{
					Name: cm.Name,
					ConfigMap: &corev1.ConfigMapVolumeSource{
						Name: cm.Name,
					},
				})

				volumeMounts = append(volumeMounts, corev1.VolumeMount{
					Name:      cm.Name,
					MountPath: "/config/" + cm.Name,
				})

				// volumeMounts = withBanksVaultsVolumeMounts(v, volumeMounts)

				configArgs = append(configArgs, "--vault-config-file", "/config/"+cm.Name+"/"+fileName)

				break
			}
		}
	}

	for _, secret := range secrets.Items {
		for _, fileName := range configFileNames {
			if _, ok := secret.Data[fileName]; ok {
				volumes = append(volumes, corev1.Volume{
					Name: secret.Name,
					Secret: &corev1.SecretVolumeSource{
						SecretName: secret.Name,
					},
				})

				volumeMounts = append(volumeMounts, corev1.VolumeMount{
					Name:      secret.Name,
					MountPath: "/config/" + secret.Name,
				})

				configArgs = append(configArgs, "--vault-config-file", "/config/"+secret.Name+"/"+fileName)

				break
			}
		}
	}

	// If Vault runs with PCSCD the configurer needs to run on the same host
	// to be able to access the shared (hostPath) UNIX socket of that daemon.
	var affinity *corev1.Affinity
	if v.Spec.UnsealConfig.HSMDaemonNeeded() {
		affinity = &corev1.Affinity{
			PodAffinity: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
					{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: v.LabelsForVault(),
						},
						TopologyKey: "kubernetes.io/hostname",
					},
				},
			},
		}
	}

	podSpec := corev1.PodSpec{
		ServiceAccountName:           v.Spec.GetServiceAccount(),
		AutomountServiceAccountToken: new(true),

		Containers: []corev1.Container{
			{
				Image:           v.Spec.GetBankVaultsImage(),
				ImagePullPolicy: corev1.PullIfNotPresent,
				Name:            "bank-vaults",
				Command:         []string{"bank-vaults", "configure"},
				Args:            append(v.Spec.UnsealConfig.ToArgs(v), configArgs...),
				Ports: []corev1.ContainerPort{{
					Name:          "metrics",
					ContainerPort: 9091,
					Protocol:      "TCP",
				}},
				Env:          withNamespaceEnv(v, withCommonEnv(v, withTLSEnv(v, false, withCredentialsEnv(v, []corev1.EnvVar{})))),
				VolumeMounts: withHSMVolumeMount(v, withTLSVolumeMount(v, withCredentialsVolumeMount(v, volumeMounts))),
				WorkingDir:   "/config",
				Resources:    getBankVaultsResource(v),
			},
		},
		Volumes:         withHSMVolume(v, withTLSVolume(v, withCredentialsVolume(v, volumes))),
		SecurityContext: withPodSecurityContext(v),
		NodeSelector:    v.Spec.NodeSelector,
		Tolerations:     v.Spec.Tolerations,
		Affinity:        affinity,
	}

	// merge provided VaultConfigurerPodSpec into the PodSpec defined above
	// containers are merged by name to allow overriding fields of existing containers
	if v.Spec.VaultConfigurerPodSpec != nil {
		userPodSpec := v.Spec.VaultConfigurerPodSpec.ToPodSpec()
		mergedContainers, err := mergeContainersByName(userPodSpec.Containers, podSpec.Containers)
		if err != nil {
			return nil, err
		}
		podSpec.Containers = mergedContainers
		userPodSpec.Containers = nil

		if err := mergo.Merge(&podSpec, *userPodSpec, mergo.WithAppendSlice); err != nil {
			return nil, err
		}
	}

	podAnnotations := withPrometheusAnnotations("9091", tlsAnnotations)

	// Annotate the pod template with a hash of externalConfig so that
	// a change in the configuration triggers a rolling restart of the configurer.
	externalConfigHash := fmt.Sprintf("%x", sha256.Sum256(v.Spec.ExternalConfigJSON()))
	podAnnotations["vault.banzaicloud.io/external-config-hash"] = externalConfigHash

	dep := &appsv1.Deployment{
		Name:        v.Name + "-configurer",
		Namespace:   v.Namespace,
		Annotations: withVaultConfigurerAnnotations(v, map[string]string{}),
		Labels:      withVaultConfigurerLabels(v, ls),
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: ls,
			},
			RevisionHistoryLimit: new(int32(0)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      withVaultConfigurerLabels(v, ls),
					Annotations: withVaultConfigurerAnnotations(v, podAnnotations),
				},
				Spec: podSpec,
			},
		},
	}
	return dep, nil
}

func deprecatedConfigMapForConfigurer(v *vaultv1alpha1.Vault) *corev1.ConfigMap {
	ls := v.LabelsForVaultConfigurer()
	return &corev1.ConfigMap{
		Name:      v.Name + "-configurer",
		Namespace: v.Namespace,
		Labels:    withVaultConfigurerLabels(v, ls),
	}
}

func secretForConfigurer(v *vaultv1alpha1.Vault) *corev1.Secret {
	ls := v.LabelsForVaultConfigurer()
	return &corev1.Secret{
		Name:      v.Name + "-configurer",
		Namespace: v.Namespace,
		Labels:    withVaultConfigurerLabels(v, ls),
		Data:      map[string][]byte{defaultConfigFile: v.Spec.ExternalConfigJSON()},
	}
}

func hostsForService(svc, namespace string) []string {
	return []string{
		svc,
		svc + "." + namespace,
		svc + "." + namespace + ".svc.cluster.local",
	}
}

func hostsAndIPsForVault(v *vaultv1alpha1.Vault, service *corev1.Service) []string {
	hostsAndIPs := []string{"127.0.0.1"}

	hostsAndIPs = append(hostsAndIPs, hostsForService(v.Name, v.Namespace)...)
	hostsAndIPs = append(hostsAndIPs, loadBalancerIngressPoints(service)...)

	// Add additional TLS hosts from the Vault Spec
	for _, additionalHost := range v.Spec.TLSAdditionalHosts {
		if additionalHost != "" {
			hostsAndIPs = append(hostsAndIPs, additionalHost)
		}
	}

	if v.Spec.Size > 1 {
		for i := 0; i < int(v.Spec.Size); i++ {
			hostsAndIPs = append(hostsAndIPs,
				hostsForService(perInstanceVaultServiceName(v.Name, i), v.Namespace)...)
		}
	}

	return hostsAndIPs
}

func loadBalancerIngressPoints(service *corev1.Service) []string {
	var hostsAndIPs []string

	// Use defined IP
	if service.Spec.LoadBalancerIP != "" {
		hostsAndIPs = append(hostsAndIPs, service.Spec.LoadBalancerIP)

		// Use allocated IP or Hostname
	} else {
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			if ingress.IP != "" {
				hostsAndIPs = append(hostsAndIPs, ingress.IP)
			}
			if ingress.Hostname != "" {
				hostsAndIPs = append(hostsAndIPs, ingress.Hostname)
			}
		}
	}
	return hostsAndIPs
}

// populateTLSSecret will populate a secret containing a TLS chain
func populateTLSSecret(v *vaultv1alpha1.Vault, service *corev1.Service, secret *corev1.Secret) (time.Time, error) {
	hostsAndIPs := hostsAndIPsForVault(v, service)

	certMgr, err := bvtls.NewCertificateManager(strings.Join(hostsAndIPs, ","), "8760h")
	if err != nil {
		return time.Time{}, err
	}

	if secret == nil {
		return time.Time{}, errors.New("a nil secret was passed into populateTLSSecret, please instantiate the secret first")
	}

	// These will be empty if the keys don't exist on the Data map
	caCrt := secret.Data["ca.crt"]
	caKey := secret.Data["ca.key"]

	// Load the existing certificate authority
	// Check that the CA certificate and key are not empty
	// We explicitly do not regenerate the CA if there is an error loading it
	// replacing an existing CA unexpectedly (in case of an error) is likely
	// to be worse than not renewing it
	err = certMgr.LoadCA(caCrt, caKey, v.Spec.GetTLSExpiryThreshold())

	// If the CA is expired, empty or not valid but not errored - create a new chain
	if err == bvtls.ErrExpiredCA || err == bvtls.ErrEmptyCA {
		log.Info("TLS CA will be regenerated due to: ", "error", err.Error())

		err = certMgr.NewChain()
		if err != nil {
			return time.Time{}, err
		}
	} else if err != nil {
		return time.Time{}, err
	}

	// Generate a server certificate
	err = certMgr.GenerateServer()
	if err != nil {
		return time.Time{}, err
	}

	secret.Name = v.Name + "-tls"
	secret.Namespace = v.Namespace
	secret.Labels = withVaultLabels(v, v.LabelsForVault())
	secret.Annotations = withVaultAnnotations(v, getCommonAnnotations(v, map[string]string{}))
	secret.StringData = map[string]string{}
	secret.StringData["ca.crt"] = certMgr.Chain.CACert
	secret.StringData["ca.key"] = certMgr.Chain.CAKey
	secret.StringData["server.crt"] = certMgr.Chain.ServerCert
	secret.StringData["server.key"] = certMgr.Chain.ServerKey

	tlsExpiration, err := bvtls.GetCertExpirationDate([]byte(certMgr.Chain.ServerCert))
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to get certificate expiration: %v", err)
	}

	return tlsExpiration, nil
}

// statefulSetForVault returns a Vault StatefulSet object
func statefulSetForVault(v *vaultv1alpha1.Vault, externalSecretsToWatchItems []corev1.Secret, restartAnnotations map[string]string, service *corev1.Service) (*appsv1.StatefulSet, error) {
	ls := v.LabelsForVault()
	replicas := v.Spec.Size

	// validate configuration
	if replicas > 1 && !v.Spec.HasHAStorage() {
		return nil, fmt.Errorf("more than 1 replicas are not supported without HA storage backend")
	}

	configSizeLimit := resource.MustParse("1Mi")

	volumes := withTLSVolume(v, withCredentialsVolume(v, []corev1.Volume{
		{
			Name: "vault-raw-config",
			Secret: &corev1.SecretVolumeSource{
				SecretName: v.Name + "-raw-config",
			},
		},
		{
			Name: "vault-config",
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: &configSizeLimit,
			},
		},
	}))

	volumes = withHSMVolume(v, withStatsdVolume(v, withAuditLogVolume(v, volumes)))

	volumeMounts := withTLSVolumeMount(v, withCredentialsVolumeMount(v, []corev1.VolumeMount{
		{
			Name:      "vault-config",
			MountPath: v.Spec.GetConfigPath(),
		},
	}))

	volumeMounts = withAuditLogVolumeMount(v, volumeMounts)

	unsealCommand := []string{"bank-vaults", "unseal", "--init"}

	if v.Spec.IsAutoUnseal() {
		unsealCommand = append(unsealCommand, "--auto")
	}

	if v.Spec.IsRaftStorage() {
		raftLeaderAddress := v.Name
		raftApiScheme := v.Spec.GetAPIScheme()
		if v.Spec.IsRaftBootstrapFollower() {
			raftLeaderAddress = v.Spec.RaftLeaderAddress
			if v.Spec.RaftLeaderApiSchemeOverride != "" {
				raftApiScheme = v.Spec.RaftLeaderApiSchemeOverride
			}
		}

		unsealCommand = append(unsealCommand, "--raft", "--raft-leader-address", raftApiScheme+"://"+raftLeaderAddress+":8200")

		if v.Spec.IsRaftBootstrapFollower() {
			unsealCommand = append(unsealCommand, "--raft-secondary")
		}
	} else if v.Spec.IsRaftHAStorage() {
		unsealCommand = append(unsealCommand, "--raft-ha-storage")
	}

	_, containerPorts := getServicePorts(v)

	containers := withVeleroContainer(v, withStatsDContainer(v, withAuditLogContainer(v, []corev1.Container{
		{
			Image:           v.Spec.GetVaultImage(),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Name:            "vault",
			Args:            []string{"server"},
			Ports:           containerPorts,
			Env: withClusterAddr(v, service, withCredentialsEnv(v, withVaultEnv(v, withEntrypointSkipEnv(v, []corev1.EnvVar{
				{
					Name: "VAULT_K8S_POD_NAME",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{
							FieldPath: "metadata.name",
						},
					},
				},
				{
					Name:  "VAULT_API_ADDR",
					Value: fmt.Sprintf("%s://$(VAULT_K8S_POD_NAME).%s.svc:%d", strings.ToLower(string(getVaultURIScheme(v))), v.Namespace, v.Spec.GetAPIPort()),
				},
			})))),
			SecurityContext: withContainerSecurityContext(v),
			// This probe allows Vault extra time to be responsive in a HTTPS manner during startup
			// See: https://www.vaultproject.io/api/system/init.html
			StartupProbe: &corev1.Probe{
				HTTPGet: &corev1.HTTPGetAction{
					Scheme: getVaultURIScheme(v),
					Port:   intstr.FromString(v.Spec.GetAPIPortName()),
					Path:   "/v1/sys/init",
				},
				PeriodSeconds:    10,
				FailureThreshold: 18,
			},
			// This probe makes sure Vault is responsive in a HTTPS manner
			// See: https://www.vaultproject.io/api/system/health.html
			LivenessProbe: &corev1.Probe{
				HTTPGet: &corev1.HTTPGetAction{
					Scheme: getVaultURIScheme(v),
					Port:   intstr.FromString(v.Spec.GetAPIPortName()),
					Path:   "/v1/sys/health?standbyok=true",
				},
			},
			// This probe makes sure that only the active Vault instance gets traffic
			// See: https://www.vaultproject.io/api/system/health.html
			ReadinessProbe: &corev1.Probe{
				HTTPGet: &corev1.HTTPGetAction{
					Scheme: getVaultURIScheme(v),
					Port:   intstr.FromString(v.Spec.GetAPIPortName()),
					Path:   "/v1/sys/health?standbyok=true&perfstandbyok=true&drsecondarycode=299",
				},
				PeriodSeconds:    5,
				FailureThreshold: 2,
			},
			VolumeMounts: withVaultVolumeMounts(v, volumeMounts),
			Resources:    getVaultResource(v),
		},
		{
			Image:           v.Spec.GetBankVaultsImage(),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Name:            "bank-vaults",
			Command:         unsealCommand,
			Args:            v.Spec.UnsealConfig.ToArgs(v),
			Env: withSidecarEnv(v, withTLSEnv(v, true, withCredentialsEnv(v, withCommonEnv(v, []corev1.EnvVar{
				{
					Name: "POD_NAME",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{
							FieldPath: "metadata.name",
						},
					},
				},
			})))),
			Ports: []corev1.ContainerPort{{
				Name:          "metrics",
				ContainerPort: 9091,
				Protocol:      "TCP",
			}},
			VolumeMounts: withHSMVolumeMount(v, withBanksVaultsVolumeMounts(v, withTLSVolumeMount(v, withCredentialsVolumeMount(v, []corev1.VolumeMount{})))),
			Resources:    getBankVaultsResource(v),
		},
	})))

	if v.Spec.UnsealConfig.HSMDaemonNeeded() {
		containers = append(containers, corev1.Container{
			Image:           v.Spec.GetBankVaultsImage(),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Name:            "bank-vaults-hsm-pcscd",
			Command:         []string{"pcscd-entrypoint.sh"},
			VolumeMounts:    withHSMVolumeMount(v, nil),
			Resources:       getHSMDaemonResource(v),
			SecurityContext: &corev1.SecurityContext{
				Privileged: new(true),
				RunAsUser:  new(int64(0)),
			},
		})
	}
	containers = withVaultContainers(v, containers)

	affinity := &corev1.Affinity{
		PodAntiAffinity: getPodAntiAffinity(v),
		NodeAffinity:    getNodeAffinity(v),
	}
	if v.Spec.Affinity != nil {
		affinity = v.Spec.Affinity
	}

	podSpec := corev1.PodSpec{
		Affinity: affinity,

		ServiceAccountName:           v.Spec.GetServiceAccount(),
		AutomountServiceAccountToken: new(true),

		InitContainers: withVaultInitContainers(v, []corev1.Container{
			{
				Image:           v.Spec.GetBankVaultsImage(),
				ImagePullPolicy: corev1.PullIfNotPresent,
				Name:            "config-templating",
				Command:         []string{"template", "-template", fmt.Sprintf("/tmp/vault-config.json:%s/vault.json", v.Spec.GetConfigPath())},
				Env: withCredentialsEnv(v, withVaultEnv(v, []corev1.EnvVar{
					{
						Name: "POD_NAME",
						ValueFrom: &corev1.EnvVarSource{
							FieldRef: &corev1.ObjectFieldSelector{
								FieldPath: "metadata.name",
							},
						},
					},
				})),
				VolumeMounts: withVaultVolumeMounts(v, append(volumeMounts, corev1.VolumeMount{
					Name:      "vault-raw-config",
					MountPath: "/tmp",
				})),
				Resources: getVaultResource(v),
			},
		}),

		Containers:      containers,
		Volumes:         withVaultVolumes(v, volumes),
		SecurityContext: withPodSecurityContext(v),
		NodeSelector:    v.Spec.NodeSelector,
		Tolerations:     v.Spec.Tolerations,
	}

	// merge provided VaultPodSpec into the PodSpec defined above
	// containers and init containers are merged by name to allow overriding fields of existing containers
	if v.Spec.VaultPodSpec != nil {
		userPodSpec := v.Spec.VaultPodSpec.ToPodSpec()
		mergedContainers, err := mergeContainersByName(userPodSpec.Containers, podSpec.Containers)
		if err != nil {
			return nil, err
		}
		podSpec.Containers = mergedContainers
		userPodSpec.Containers = nil

		mergedInitContainers, err := mergeContainersByName(userPodSpec.InitContainers, podSpec.InitContainers)
		if err != nil {
			return nil, err
		}
		podSpec.InitContainers = mergedInitContainers
		userPodSpec.InitContainers = nil

		if err := mergo.Merge(&podSpec, *userPodSpec, mergo.WithAppendSlice); err != nil {
			return nil, err
		}
	}

	// merge provided VaultContainerSpec into the Vault Container defined above
	// scalar fields from VaultContainerSpec override operator defaults, slices are appended
	if err := mergo.Merge(&podSpec.Containers[0], v.Spec.VaultContainerSpec, mergo.WithOverride, mergo.WithAppendSlice); err != nil {
		return nil, err
	}

	return &appsv1.StatefulSet{
		Name:        v.Name,
		Namespace:   v.Namespace,
		Annotations: withVaultAnnotations(v, getCommonAnnotations(v, map[string]string{})),
		Labels:      withVaultLabels(v, ls),
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{
					Partition: new(int32),
				},
			},
			PodManagementPolicy: v.Spec.GetPodManagementPolicy(),
			Selector: &metav1.LabelSelector{
				MatchLabels: ls,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: withVaultLabels(v, ls),
					// The Velero hooks go before vaultAnnotations so that they
					// can be overridden there.
					Annotations: withRestartAnnotations(restartAnnotations,
						withVaultAnnotations(v,
							withVeleroAnnotations(v,
								withVaultWatchedExternalSecrets(v, externalSecretsToWatchItems,
									withPrometheusAnnotations("9102",
										getCommonAnnotations(v, map[string]string{})))))),
				},
				Spec: podSpec,
			},
			VolumeClaimTemplates: v.Spec.GetVolumeClaimTemplates(),
		},
	}, nil
}

// Annotations Functions

func getCommonAnnotations(v *vaultv1alpha1.Vault, annotations map[string]string) map[string]string {
	maps.Copy(annotations, v.Spec.GetAnnotations())

	return annotations
}

func withPrometheusAnnotations(prometheusPort string, annotations map[string]string) map[string]string {
	if prometheusPort == "" {
		prometheusPort = "9102"
	}

	annotations["prometheus.io/scrape"] = "true"
	annotations["prometheus.io/path"] = "/metrics"
	annotations["prometheus.io/port"] = prometheusPort

	return annotations
}

func withVaultAnnotations(v *vaultv1alpha1.Vault, annotations map[string]string) map[string]string {
	maps.Copy(annotations, v.Spec.GetVaultAnnotations())

	return annotations
}

func withVeleroAnnotations(v *vaultv1alpha1.Vault, annotations map[string]string) map[string]string {
	if v.Spec.VeleroEnabled {
		path := v.Spec.GetVeleroFsfreezePath()
		veleroAnnotations := map[string]string{
			"pre.hook.backup.velero.io/container":  "velero-fsfreeze",
			"pre.hook.backup.velero.io/command":    fsfreezeCommand("--freeze", path),
			"post.hook.backup.velero.io/container": "velero-fsfreeze",
			"post.hook.backup.velero.io/command":   fsfreezeCommand("--unfreeze", path),
		}

		maps.Copy(annotations, veleroAnnotations)
	}

	return annotations
}

// fsfreezeCommand returns the fsfreeze command of a Velero hook as the JSON
// array Velero expects. The elements are joined with ", " as the hooks always
// were, so that the pod template of existing clusters doesn't change.
func fsfreezeCommand(flag, path string) string {
	args := []string{"/sbin/fsfreeze", flag, path}
	quoted := make([]string, len(args))
	for i, arg := range args {
		b, _ := json.Marshal(arg)
		quoted[i] = string(b)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func withVaultConfigurerAnnotations(v *vaultv1alpha1.Vault, annotations map[string]string) map[string]string {
	maps.Copy(annotations, v.Spec.GetVaultConfigurerAnnotations())

	return annotations
}

func withVaultWatchedExternalSecrets(_ *vaultv1alpha1.Vault, secrets []corev1.Secret, annotations map[string]string) map[string]string {
	if len(secrets) == 0 {
		// No Labels Selector was defined in the spec , return the annotations without changes
		return annotations
	}

	// Calculate SHASUM of all data fields in all secrets
	secretValues := []string{}
	for _, secret := range secrets {
		for key, value := range secret.Data {
			secretValues = append(secretValues, key+"="+string(value[:]))
		}
	}

	sort.Strings(secretValues)

	h := hmac.New(sha256.New, []byte(""))
	h.Write([]byte(strings.Join(secretValues, ";;")))

	// Set the Annotation
	annotations["vault.banzaicloud.io/watched-secrets-sum"] = fmt.Sprintf("%x", h.Sum(nil))

	return annotations
}

func withRestartAnnotations(restartAnnotations, annotations map[string]string) map[string]string {
	maps.Copy(annotations, restartAnnotations)

	return annotations
}

// TLS Functions
func withTLSEnv(v *vaultv1alpha1.Vault, localhost bool, envs []corev1.EnvVar) []corev1.EnvVar {
	host := fmt.Sprintf("%s.%s", v.Name, v.Namespace)
	if localhost {
		host = "127.0.0.1"
	}
	if !v.Spec.IsTLSDisabled() {
		envs = append(envs, []corev1.EnvVar{
			{
				Name:  api.EnvVaultAddress,
				Value: fmt.Sprintf("https://%s:8200", host),
			},
			{
				Name:  api.EnvVaultCACert,
				Value: "/vault/tls/ca.crt",
			},
		}...)
	} else {
		envs = append(envs, corev1.EnvVar{
			Name:  api.EnvVaultAddress,
			Value: fmt.Sprintf("http://%s:8200", host),
		})
	}
	return envs
}

func withTLSVolume(v *vaultv1alpha1.Vault, volumes []corev1.Volume) []corev1.Volume {
	if !v.Spec.IsTLSDisabled() {
		if v.Spec.ExistingTLSSecretName != "" {
			volumes = append(volumes, corev1.Volume{
				Name: "vault-tls",
				Secret: &corev1.SecretVolumeSource{
					SecretName: v.Spec.ExistingTLSSecretName,
					Items: []corev1.KeyToPath{
						{
							Key:  "ca.crt",
							Path: "ca.crt",
						},
						{
							Key:  "tls.crt",
							Path: "server.crt",
						},
						{
							Key:  "tls.key",
							Path: "server.key",
						},
					},
				},
			})
		} else {
			volumes = append(volumes, corev1.Volume{
				Name: "vault-tls",
				Secret: &corev1.SecretVolumeSource{
					SecretName: v.Name + "-tls",
				},
			})
		}
	}
	return volumes
}

func withTLSVolumeMount(v *vaultv1alpha1.Vault, volumeMounts []corev1.VolumeMount) []corev1.VolumeMount {
	if !v.Spec.IsTLSDisabled() {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "vault-tls",
			MountPath: "/vault/tls",
		})
	}
	return volumeMounts
}

func configMapForStatsD(v *vaultv1alpha1.Vault) *corev1.ConfigMap {
	ls := v.LabelsForVault()
	statsdConfig := v.Spec.StatsdConfig
	if statsdConfig == "" {
		statsdConfig = `mappings:
        - match: vault.route.*.*
          name: "vault_route"
          labels:
            method: "$1"
            path: "$2"`
	}
	cm := &corev1.ConfigMap{
		Name:      v.Name + "-statsd-mapping",
		Namespace: v.Namespace,
		Labels:    ls,
		Data:      map[string]string{"statsd-mapping.conf": statsdConfig},
	}
	return cm
}

func configMapForFluentD(v *vaultv1alpha1.Vault) *corev1.ConfigMap {
	ls := v.LabelsForVault()
	fluentdConfFile := v.Spec.FluentDConfFile
	if fluentdConfFile == "" {
		fluentdConfFile = "fluent.conf"
	}
	cm := &corev1.ConfigMap{
		Name:      v.Name + "-fluentd-config",
		Namespace: v.Namespace,
		Labels:    ls,
		Data:      map[string]string{fluentdConfFile: v.Spec.FluentDConfig},
	}
	return cm
}

func withCredentialsEnv(v *vaultv1alpha1.Vault, envs []corev1.EnvVar) []corev1.EnvVar {
	env := v.Spec.CredentialsConfig.Env
	path := v.Spec.CredentialsConfig.Path
	if env != "" {
		envs = append(envs, corev1.EnvVar{
			Name:  env,
			Value: path,
		})
	}
	return envs
}

// withClusterAddr overrides cluster_addr with the env var in multi-cluster deployments
func withClusterAddr(v *vaultv1alpha1.Vault, service *corev1.Service, envs []corev1.EnvVar) []corev1.EnvVar {
	value := ""
	ingressPoints := loadBalancerIngressPoints(service)

	if len(ingressPoints) > 0 {
		value = ingressPoints[len(ingressPoints)-1]
	}

	// Only applies to multi-cluster setups:
	// This currently allows only one instance per cluster,
	// since the cluster_addr is bound to the LB address.
	// Possible workaround: 1 LB/Vault member instance.
	if value != "" && v.Spec.RaftLeaderAddress != "" {
		envs = append(envs, corev1.EnvVar{
			Name:  "VAULT_CLUSTER_ADDR",
			Value: "https://" + value + ":8201",
		})
		envs = append(envs, corev1.EnvVar{
			Name:  "VAULT_API_ADDR",
			Value: v.Spec.GetAPIScheme() + "://" + value + ":8200",
		})
	}

	return envs
}

func withCredentialsVolume(v *vaultv1alpha1.Vault, volumes []corev1.Volume) []corev1.Volume {
	secretName := v.Spec.CredentialsConfig.SecretName
	if secretName != "" {
		volumes = append(volumes, corev1.Volume{
			Name: secretName,
			Secret: &corev1.SecretVolumeSource{
				SecretName: secretName,
			},
		})
	}
	return volumes
}

func withCredentialsVolumeMount(v *vaultv1alpha1.Vault, volumeMounts []corev1.VolumeMount) []corev1.VolumeMount {
	secretName := v.Spec.CredentialsConfig.SecretName
	path := v.Spec.CredentialsConfig.Path
	if secretName != "" {
		_, file := filepath.Split(path)
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      secretName,
			MountPath: path,
			SubPath:   file,
		})
	}
	return volumeMounts
}

func withStatsdVolume(v *vaultv1alpha1.Vault, volumes []corev1.Volume) []corev1.Volume {
	if !v.Spec.IsStatsDDisabled() {
		volumes = append(volumes, []corev1.Volume{
			{
				Name: "statsd-mapping",
				ConfigMap: &corev1.ConfigMapVolumeSource{
					Name: v.Name + "-statsd-mapping",
				},
			},
		}...)
	}
	return volumes
}

func withVaultInitContainers(v *vaultv1alpha1.Vault, containers []corev1.Container) []corev1.Container {
	return append(containers, v.Spec.VaultInitContainers...)
}

func withVaultContainers(v *vaultv1alpha1.Vault, containers []corev1.Container) []corev1.Container {
	return append(containers, v.Spec.VaultContainers...)
}

func withVeleroContainer(v *vaultv1alpha1.Vault, containers []corev1.Container) []corev1.Container {
	if v.Spec.VeleroEnabled {
		containers = append(containers, corev1.Container{
			Image:           v.Spec.GetVeleroFsfreezeImage(),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Name:            "velero-fsfreeze",
			Command:         []string{"/bin/bash", "-c", "sleep infinity"},
			VolumeMounts:    withVaultVolumeMounts(v, nil),
			SecurityContext: &corev1.SecurityContext{
				Privileged: new(true),
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("50m"),
					corev1.ResourceMemory: resource.MustParse("32Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("50m"),
					corev1.ResourceMemory: resource.MustParse("32Mi"),
				},
			},
		})
	}
	return containers
}

func withStatsDContainer(v *vaultv1alpha1.Vault, containers []corev1.Container) []corev1.Container {
	if !v.Spec.IsStatsDDisabled() {
		containers = append(containers, corev1.Container{
			Image:           v.Spec.GetStatsDImage(),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Name:            "prometheus-exporter",
			Args:            []string{"--statsd.mapping-config=/tmp/statsd-mapping.conf"},
			Ports: []corev1.ContainerPort{{
				Name:          "statsd",
				ContainerPort: 9125,
				Protocol:      "UDP",
			}, {
				Name:          "prometheus",
				ContainerPort: 9102,
				Protocol:      "TCP",
			}},
			VolumeMounts: []corev1.VolumeMount{{
				Name:      "statsd-mapping",
				MountPath: "/tmp/",
			}},
			Resources: getPrometheusExporterResource(v),
			Env:       withSidecarEnv(v, []corev1.EnvVar{}),
		})
	}
	return containers
}

func withAuditLogVolume(v *vaultv1alpha1.Vault, volumes []corev1.Volume) []corev1.Volume {
	if v.Spec.IsFluentDEnabled() {
		volumes = append(volumes, []corev1.Volume{
			{
				Name:     "vault-auditlogs",
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
			{
				Name: "fluentd-config",
				ConfigMap: &corev1.ConfigMapVolumeSource{
					Name: v.Name + "-fluentd-config",
				},
			},
		}...)
	}
	return volumes
}

func withAuditLogVolumeMount(v *vaultv1alpha1.Vault, volumeMounts []corev1.VolumeMount) []corev1.VolumeMount {
	if v.Spec.IsFluentDEnabled() {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "vault-auditlogs",
			MountPath: "/vault/logs",
		})
	}
	return volumeMounts
}

func withAuditLogContainer(v *vaultv1alpha1.Vault, containers []corev1.Container) []corev1.Container {
	if v.Spec.IsFluentDEnabled() {
		containers = append(containers, corev1.Container{
			Image:           v.Spec.GetFluentDImage(),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Name:            "auditlog-exporter",
			VolumeMounts: withCredentialsVolumeMount(v, []corev1.VolumeMount{
				{
					Name:      "vault-auditlogs",
					MountPath: "/vault/logs",
				},
				{
					Name:      "fluentd-config",
					MountPath: v.Spec.GetFluentDConfMountPath(),
				},
			}),
			Resources: getFluentDResource(v),
			Env:       withSidecarEnv(v, []corev1.EnvVar{}),
		})
	}
	return containers
}

// Share the PCSLite Unix Socket across the host:
// https://salsa.debian.org/rousseau/PCSC/blob/master/src/pcscd.h.in#L50
func withHSMVolume(v *vaultv1alpha1.Vault, volumes []corev1.Volume) []corev1.Volume {
	if v.Spec.UnsealConfig.HSMDaemonNeeded() {
		volumes = append(volumes, corev1.Volume{
			Name: "hsm-pcscd",
			HostPath: &corev1.HostPathVolumeSource{
				Path: "/var/run/pcscd/",
			},
		})
	}
	return volumes
}

func withHSMVolumeMount(v *vaultv1alpha1.Vault, volumeMounts []corev1.VolumeMount) []corev1.VolumeMount {
	if v.Spec.UnsealConfig.HSMDaemonNeeded() {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "hsm-pcscd",
			MountPath: "/var/run/pcscd/",
		})
	}
	return volumeMounts
}

func getPodAntiAffinity(v *vaultv1alpha1.Vault) *corev1.PodAntiAffinity {
	if v.Spec.PodAntiAffinity == "" {
		return nil
	}

	ls := v.LabelsForVault()
	return &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
			{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: ls,
				},
				TopologyKey: v.Spec.PodAntiAffinity,
			},
		},
	}
}

func getNodeAffinity(v *vaultv1alpha1.Vault) *corev1.NodeAffinity {
	if v.Spec.NodeAffinity.Size() == 0 {
		return nil
	}
	return &v.Spec.NodeAffinity
}

func getVaultURIScheme(v *vaultv1alpha1.Vault) corev1.URIScheme {
	if v.Spec.IsTLSDisabled() {
		return corev1.URISchemeHTTP
	}
	return corev1.URISchemeHTTPS
}

func withBanksVaultsVolumeMounts(v *vaultv1alpha1.Vault, volumeMounts []corev1.VolumeMount) []corev1.VolumeMount {
	index := map[string]corev1.VolumeMount{}
	for _, v := range append(volumeMounts, v.Spec.BankVaultsVolumeMounts...) {
		index[v.Name] = v
	}

	volumeMounts = []corev1.VolumeMount{}
	for _, v := range index {
		volumeMounts = append(volumeMounts, v)
	}

	sort.Slice(volumeMounts, func(i, j int) bool { return volumeMounts[i].Name < volumeMounts[j].Name })
	return volumeMounts
}

func withVaultVolumes(v *vaultv1alpha1.Vault, volumes []corev1.Volume) []corev1.Volume {
	index := map[string]corev1.Volume{}
	for _, v := range append(volumes, v.Spec.Volumes...) {
		index[v.Name] = v
	}

	volumes = []corev1.Volume{}
	for _, v := range index {
		volumes = append(volumes, v)
	}

	sort.Slice(volumes, func(i, j int) bool { return volumes[i].Name < volumes[j].Name })
	return volumes
}

func withVaultVolumeMounts(v *vaultv1alpha1.Vault, volumeMounts []corev1.VolumeMount) []corev1.VolumeMount {
	index := map[string]corev1.VolumeMount{}
	for _, v := range append(volumeMounts, v.Spec.VolumeMounts...) {
		index[v.Name] = v
	}

	volumeMounts = []corev1.VolumeMount{}
	for _, v := range index {
		volumeMounts = append(volumeMounts, v)
	}

	sort.Slice(volumeMounts, func(i, j int) bool { return volumeMounts[i].Name < volumeMounts[j].Name })
	return volumeMounts
}

func withSecretInit(v *vaultv1alpha1.Vault, envs []corev1.EnvVar) []corev1.EnvVar {
	return append(envs, v.Spec.SecretInitsConfig...)
}

func withVaultEnv(v *vaultv1alpha1.Vault, envs []corev1.EnvVar) []corev1.EnvVar {
	// Left in to support backwards compatibility
	if v.Spec.VaultEnvsConfig != nil {
		handleDeprecatedEnvs(v)
	}

	return withSecretInit(v, envs)
}

// handleDeprecatedEnvs replaces deprecated envs with new ones
func handleDeprecatedEnvs(v *vaultv1alpha1.Vault) {
	for _, env := range v.Spec.VaultEnvsConfig {
		switch env.Name {
		case "VAULT_JSON_LOG":
			env.Name = "SECRET_INIT_JSON_LOG"
		case "VAULT_ENV_LOG_SERVER":
			env.Name = "SECRET_INIT_LOG_SERVER"
		case "VAULT_ENV_DAEMON":
			env.Name = "SECRET_INIT_DAEMON"
		case "VAULT_ENV_DELAY":
			env.Name = "SECRET_INIT_DELAY"
		case "VAULT_ENV_FROM_PATH":
			env.Name = "VAULT_FROM_PATH"
		case "VAULT_ENV_PASSTHROUGH":
			env.Name = "VAULT_PASSTHROUGH"
		}

		v.Spec.SecretInitsConfig = append(v.Spec.SecretInitsConfig, env)
	}
}

func withCommonEnv(v *vaultv1alpha1.Vault, envs []corev1.EnvVar) []corev1.EnvVar {
	return append(envs, v.Spec.EnvsConfig...)
}

func withSidecarEnv(v *vaultv1alpha1.Vault, envs []corev1.EnvVar) []corev1.EnvVar {
	return append(envs, v.Spec.SidecarEnvsConfig...)
}

func withNamespaceEnv(v *vaultv1alpha1.Vault, envs []corev1.EnvVar) []corev1.EnvVar {
	return append(envs, []corev1.EnvVar{
		{
			Name:  "NAMESPACE",
			Value: v.GetObjectMeta().GetNamespace(),
		},
	}...)
}

func withContainerSecurityContext(v *vaultv1alpha1.Vault) *corev1.SecurityContext {
	// When platform-managed security context is enabled, let the platform (e.g. OpenShift SCC)
	// own the container security context instead of injecting capabilities it may forbid.
	if v.Spec.PlatformManagedSecurityContext {
		return nil
	}
	// IPC_LOCK and SETFCAP are only needed to support memory locking (mlock). When the operator
	// is told to skip them, return an empty security context so the vault container can meet the
	// PodSecurity "restricted" profile — the injected add would otherwise be forbidden and cannot
	// be removed via vaultContainerSpec, whose capabilities merge appends.
	if v.Spec.SkipVaultContainerCapabilities {
		return &corev1.SecurityContext{}
	}
	return &corev1.SecurityContext{
		Capabilities: &corev1.Capabilities{
			Add: []corev1.Capability{"IPC_LOCK", "SETFCAP"},
		},
	}
}

func withEntrypointSkipEnv(v *vaultv1alpha1.Vault, envs []corev1.EnvVar) []corev1.EnvVar {
	if !v.Spec.ShouldSkipEntrypointSetup() {
		return envs
	}
	return append(envs,
		corev1.EnvVar{Name: "SKIP_CHOWN", Value: "true"},
		corev1.EnvVar{Name: "SKIP_SETCAP", Value: "true"},
	)
}

func withPodSecurityContext(v *vaultv1alpha1.Vault) *corev1.PodSecurityContext {
	// When platform-managed security context is enabled, return nil to let the platform assign the security context
	if v.Spec.PlatformManagedSecurityContext {
		return nil
	}
	if v.Spec.SecurityContext.Size() == 0 {
		vaultGID := int64(1000)
		return &corev1.PodSecurityContext{
			FSGroup: &vaultGID,
		}
	}
	return &v.Spec.SecurityContext
}

// Extend Labels with Vault User defined ones
// Does not change original labels object but return a new one
func withVaultLabels(v *vaultv1alpha1.Vault, labels map[string]string) map[string]string {
	l := map[string]string{}
	maps.Copy(l, labels)
	maps.Copy(l, v.Spec.GetVaultLabels())

	return l
}

// Extend Labels with Vault Configurer User defined ones
// Does not change original labels object but return a new one
func withVaultConfigurerLabels(v *vaultv1alpha1.Vault, labels map[string]string) map[string]string {
	l := map[string]string{}
	maps.Copy(l, labels)
	maps.Copy(l, v.Spec.GetVaultConfigurerLabels())

	return l
}

// podList returns a corev1.PodList object
func podList() *corev1.PodList {
	return &corev1.PodList{
		Kind:       "Pod",
		APIVersion: "v1",
	}
}

// getPodNames returns the pod names of the array of pods passed in
func getPodNames(pods []corev1.Pod) []string {
	podNames := []string{}
	for _, pod := range pods {
		podNames = append(podNames, pod.Name)
	}
	sort.Strings(podNames)
	return podNames
}

// getVaultResource return resource in spec or return pre-defined resource if not configurated
func getVaultResource(v *vaultv1alpha1.Vault) corev1.ResourceRequirements {
	if v.Spec.Resources != nil && v.Spec.Resources.Vault != nil {
		return *v.Spec.Resources.Vault
	}

	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}
}

// getBankVaultsResource return resource in spec or return pre-defined resource if not configurated
func getBankVaultsResource(v *vaultv1alpha1.Vault) corev1.ResourceRequirements {
	if v.Spec.Resources != nil && v.Spec.Resources.BankVaults != nil {
		return *v.Spec.Resources.BankVaults
	}

	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
}

// getHSMDaemonResource return resource in spec or return pre-defined resource if not configurated
func getHSMDaemonResource(v *vaultv1alpha1.Vault) corev1.ResourceRequirements {
	if v.Spec.Resources != nil && v.Spec.Resources.HSMDaemon != nil {
		return *v.Spec.Resources.HSMDaemon
	}

	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
}

// getPrometheusExporterResource return resource in spec or return pre-defined resource if not configurated
func getPrometheusExporterResource(v *vaultv1alpha1.Vault) corev1.ResourceRequirements {
	if v.Spec.Resources != nil && v.Spec.Resources.PrometheusExporter != nil {
		return *v.Spec.Resources.PrometheusExporter
	}

	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
}

// getFluentDResource return resource in spec or return pre-defined resource if not configurated
func getFluentDResource(v *vaultv1alpha1.Vault) corev1.ResourceRequirements {
	if v.Spec.Resources != nil && v.Spec.Resources.FluentD != nil {
		return *v.Spec.Resources.FluentD
	}

	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
}

func (r *ReconcileVault) distributeCACertificate(ctx context.Context, v *vaultv1alpha1.Vault, caSecretKey client.ObjectKey) error {
	// Get the current version of the TLS Secret
	var currentSecret corev1.Secret
	err := r.client.Get(ctx, caSecretKey, &currentSecret)
	if err != nil {
		return fmt.Errorf("failed to query current secret for vault: %v", err)
	}

	// We need the CA certificate only
	if currentSecret.Type == corev1.SecretTypeTLS {
		currentSecret.Type = corev1.SecretTypeOpaque
		delete(currentSecret.Data, corev1.TLSCertKey)
		delete(currentSecret.Data, corev1.TLSPrivateKeyKey)
		if err := controllerutil.SetControllerReference(v, &currentSecret, r.scheme); err != nil {
			return fmt.Errorf("failed to set current secret controller reference: %v", err)
		}
	} else {
		delete(currentSecret.StringData, "server.crt")
		delete(currentSecret.StringData, "server.key")
		delete(currentSecret.StringData, "ca.key")
		delete(currentSecret.Data, "server.crt")
		delete(currentSecret.Data, "server.key")
		delete(currentSecret.Data, "ca.key")
	}

	var namespaces []string

	if v.Spec.CANamespaces[0] == "*" {
		var namespaceList corev1.NamespaceList
		if err := r.client.List(ctx, &namespaceList, &client.ListOptions{}); err != nil {
			return fmt.Errorf("failed to list namespaces: %v", err)
		}

		for _, namespace := range namespaceList.Items {
			// Skip the namespace if it's being deleted
			if namespace.DeletionTimestamp != nil {
				continue
			}
			namespaces = append(namespaces, namespace.Name)
		}
	} else {
		namespaces = v.Spec.CANamespaces
	}

	for _, namespace := range namespaces {
		if namespace != v.Namespace {
			currentSecret.SetNamespace(namespace)
			currentSecret.SetResourceVersion("")
			currentSecret.GetObjectMeta().SetUID("")
			currentSecret.SetOwnerReferences(nil)

			err = createOrUpdateObjectWithClient(ctx, r.nonNamespacedClient, &currentSecret)
			if apierrors.IsNotFound(err) {
				log.V(2).Info("can't distribute CA secret, namespace doesn't exist", "namespace", namespace)
			} else if err != nil {
				return fmt.Errorf("failed to create CA secret for vault in namespace %s: %v", namespace, err)
			}
		}
	}

	return nil
}

func certHostsAndIPsChanged(v *vaultv1alpha1.Vault, service *corev1.Service, cert *x509.Certificate) bool {
	// TODO very weak check for now
	return len(cert.DNSNames)+len(cert.IPAddresses) != len(hostsAndIPsForVault(v, service))
}

func (r *ReconcileVault) deployConfigurer(ctx context.Context, v *vaultv1alpha1.Vault, tlsAnnotations map[string]string) error {
	// Create the default config secret if it doesn't exist
	configSecret := secretForConfigurer(v)

	// Set Vault instance as the owner and controller
	err := controllerutil.SetControllerReference(v, configSecret, r.scheme)
	if err != nil {
		return err
	}

	// Since the default config type has changed to Secret now,
	// we need to delete the old ConfigMap of the configurer config.
	err = r.client.Delete(ctx, deprecatedConfigMapForConfigurer(v))
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete deprecated configurer configmap: %v", err)
	}

	err = r.createOrUpdateObject(ctx, configSecret)
	if err != nil {
		return fmt.Errorf("failed to create/update configurer configmap: %v", err)
	}

	externalConfigMaps := corev1.ConfigMapList{}
	externalConfigMapsFilter := client.ListOptions{
		LabelSelector: labels.SelectorFromSet(v.LabelsForVaultConfigurer()),
		Namespace:     v.Namespace,
	}
	if err = r.client.List(ctx, &externalConfigMaps, &externalConfigMapsFilter); err != nil {
		return fmt.Errorf("failed to list configmaps: %v", err)
	}

	externalSecrets := corev1.SecretList{}
	externalSecretsFilter := client.ListOptions{
		LabelSelector: labels.SelectorFromSet(v.LabelsForVaultConfigurer()),
		Namespace:     v.Namespace,
	}
	if err = r.client.List(ctx, &externalSecrets, &externalSecretsFilter); err != nil {
		return fmt.Errorf("failed to list secrets: %v", err)
	}

	// Create the deployment if it doesn't exist
	configurerDeployment, err := deploymentForConfigurer(v, externalConfigMaps, externalSecrets, tlsAnnotations)
	if err != nil {
		return fmt.Errorf("failed to fabricate deployment: %v", err)
	}

	// Set Vault instance as the owner and controller
	if err := controllerutil.SetControllerReference(v, configurerDeployment, r.scheme); err != nil {
		return err
	}
	err = r.createOrUpdateObject(ctx, configurerDeployment)
	if err != nil {
		return fmt.Errorf("failed to create/update configurer deployment: %v", err)
	}

	// Create the Configurer service if it doesn't exist
	configurerSer := serviceForVaultConfigurer(v)
	// Set Vault instance as the owner and controller
	if err := controllerutil.SetControllerReference(v, configurerSer, r.scheme); err != nil {
		return err
	}

	err = r.createOrUpdateObject(ctx, configurerSer)
	if err != nil {
		return fmt.Errorf("failed to create/update service: %v", err)
	}

	return nil
}

// handleStorageConfiguration checks if storage configuration is present in the Vault CRD
// and updates status with a condition if it's missing
func (r *ReconcileVault) handleStorageConfiguration(ctx context.Context, v *vaultv1alpha1.Vault) error {
	storage := v.Spec.GetStorage()
	if len(storage) == 0 {
		// Create a condition indicating the missing storage configuration
		condition := corev1.ComponentCondition{
			Type:    corev1.ComponentHealthy,
			Status:  corev1.ConditionFalse,
			Message: "storage configuration is missing",
		}

		// Update Vault's status with the new condition
		v.Status = vaultv1alpha1.VaultStatus{
			Nodes:      v.Status.Nodes,
			Leader:     v.Status.Leader,
			Conditions: []corev1.ComponentCondition{condition},
		}

		// Update Kubernetes with the new Vault status
		err := r.client.Status().Update(ctx, v)
		if err != nil {
			return err
		}

		return fmt.Errorf("storage configuration is missing")
	}

	return nil
}

// mergeContainersByName merges containers from src into dst by name.
// If a container with the same name exists in both slices, the fields from src
// are merged into dst (with override). Containers that only exist in src are appended.
func mergeContainersByName(src, dst []corev1.Container) ([]corev1.Container, error) {
	dstNames := maps.Collect(iter.Zip(seqs.ToIter(seqs.Map(seqs.FromSlice(dst), func(c corev1.Container) string { return c.Name })), iter.Repeat(true)))
	newContainers := slices.Collect(seqs.ToIter(seqs.Filter(seqs.FromSlice(src), func(c corev1.Container) bool { return !dstNames[c.Name] })))

	var err error
	result := make([]corev1.Container, 0, len(dst))
	for _, dstContainer := range dst {
		srcContainer, found := seqs.First(seqs.Filter(seqs.FromSlice(src), func(c corev1.Container) bool { return c.Name == dstContainer.Name }))
		if found {
			if mergeErr := mergo.Merge(&dstContainer, srcContainer, mergo.WithOverride, mergo.WithAppendSlice); mergeErr != nil {
				err = multierror.Append(err, fmt.Errorf("failed to merge container %s: %v", dstContainer.Name, mergeErr))
			}
		}
		result = append(result, dstContainer)
	}

	return append(result, newContainers...), err
}
