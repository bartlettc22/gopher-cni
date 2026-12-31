package kubernetes

import (
	"context"
	"errors"
	"fmt"

	v1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ErrNoSecretKey is returned if a secret exists, but doesn't have the requested key
var ErrNoSecretKey = errors.New("secret does not contain the key")

// Client is an interface for interacting with Kubernetes
// This allows for mocking in tests
type Client interface {
	GetPod(ctx context.Context, namespace, name string) (*v1.Pod, error)
	FetchSecretKey(ctx context.Context, namespace, name, key string) ([]byte, error)
	GetServiceClusterIP(ctx context.Context, namespace, name string) (string, error)
}

// scheme holds only the API groups that are used. client-go's generated clientset
// is avoided because it links in every group, which about doubles the size of the binaries.
var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(v1.AddToScheme(scheme))
	utilruntime.Must(policyv1.AddToScheme(scheme))
}

type KubeClient struct {
	client rest.Interface // for the core/v1 API
}

// newKubeClient returns a client for the API server described by config.
func newKubeClient(config *rest.Config) (*KubeClient, error) {
	config = rest.CopyConfig(config)
	config.APIPath = "/api"
	config.GroupVersion = &v1.SchemeGroupVersion
	config.NegotiatedSerializer = serializer.NewCodecFactory(scheme).WithoutConversion()
	if config.UserAgent == "" {
		config.UserAgent = rest.DefaultKubernetesUserAgent()
	}
	client, err := rest.RESTClientFor(config)
	if err != nil {
		return nil, err
	}
	return &KubeClient{client: client}, nil
}

// get reads the named object into obj.
func (k KubeClient) get(ctx context.Context, resource, namespace, name string, obj runtime.Object) error {
	return k.client.Get().UseProtobufAsDefault().
		Namespace(namespace).Resource(resource).Name(name).
		Do(ctx).Into(obj)
}

func (k KubeClient) GetPod(ctx context.Context, namespace, name string) (*v1.Pod, error) {
	pod := &v1.Pod{}
	if err := k.get(ctx, "pods", namespace, name, pod); err != nil {
		return nil, err
	}
	return pod, nil
}

func (k KubeClient) FetchSecretKey(ctx context.Context, namespace, name, key string) ([]byte, error) {
	secret := &v1.Secret{}
	if err := k.get(ctx, "secrets", namespace, name, secret); err != nil {
		return nil, err
	}
	if val, ok := secret.Data[key]; ok {
		return val, nil
	}
	return nil, fmt.Errorf("%w: secret %s/%s, key %q", ErrNoSecretKey, namespace, name, key)
}

func (k KubeClient) GetServiceClusterIP(ctx context.Context, namespace, name string) (string, error) {
	svc := &v1.Service{}
	if err := k.get(ctx, "services", namespace, name, svc); err != nil {
		return "", err
	}
	if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == "None" {
		return "", fmt.Errorf("service %s/%s has no ClusterIP", namespace, name)
	}
	return svc.Spec.ClusterIP, nil
}

// ListPodsOnNode returns the pods in all namespaces that are assigned to the node
// and match the label selector.
func (k KubeClient) ListPodsOnNode(ctx context.Context, nodeName, labelSelector string) ([]v1.Pod, error) {
	list := &v1.PodList{}
	err := k.client.Get().UseProtobufAsDefault().
		Resource("pods").
		Param("fieldSelector", fields.OneTermEqualSelector("spec.nodeName", nodeName).String()).
		Param("labelSelector", labelSelector).
		Do(ctx).Into(list)
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// EvictPod evicts the pod, unless it has changed since it was read.
func (k KubeClient) EvictPod(ctx context.Context, pod *v1.Pod) error {
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
		DeleteOptions: &metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion},
		},
	}
	return k.client.Post().
		Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
		Body(eviction).Do(ctx).Error()
}

// NewClientFromConfigFile returns a Kubernetes client from the given kubeconfig file
func NewClientFromConfigFile(kubeConfigFile string) (Client, error) {
	kubeconfig, err := clientcmd.BuildConfigFromFlags("", kubeConfigFile)
	if err != nil {
		return nil, fmt.Errorf("failed building kubernetes config with kubeconfig %s: %w", kubeConfigFile, err)
	}

	client, err := newKubeClient(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("failed setting up kubernetes client with kubeconfig: %w", err)
	}

	return client, nil
}

// NewInClusterClient returns a Kubernetes client using in-cluster configuration
// This should be used when running inside a Kubernetes pod
func NewInClusterClient() (*KubeClient, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get in-cluster config: %w", err)
	}

	client, err := newKubeClient(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	return client, nil
}
