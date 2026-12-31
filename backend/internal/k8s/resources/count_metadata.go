package resources

import (
	"context"
	"encoding/json"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

// Use only the selected cluster's existing impersonated client and a closed
// list of counted resources. No discovery, extra permissions or second LIST.
// A new kind or nonstandard client uses its normal typed adapter.
func countEndpoint(cs kubernetes.Interface, kind string) (rest.Interface, string) {
	client, ok := cs.(*kubernetes.Clientset)
	if !ok {
		return nil, ""
	}
	switch kind {
	case "nodes":
		return client.CoreV1().RESTClient(), "NodeList"
	case "namespaces":
		return client.CoreV1().RESTClient(), "NamespaceList"
	case "persistentvolumes":
		return client.CoreV1().RESTClient(), "PersistentVolumeList"
	case "persistentvolumeclaims":
		return client.CoreV1().RESTClient(), "PersistentVolumeClaimList"
	case "pods":
		return client.CoreV1().RESTClient(), "PodList"
	case "services":
		return client.CoreV1().RESTClient(), "ServiceList"
	case "configmaps":
		return client.CoreV1().RESTClient(), "ConfigMapList"
	case "serviceaccounts":
		return client.CoreV1().RESTClient(), "ServiceAccountList"
	case "resourcequotas":
		return client.CoreV1().RESTClient(), "ResourceQuotaList"
	case "limitranges":
		return client.CoreV1().RESTClient(), "LimitRangeList"
	case "storageclasses":
		return client.StorageV1().RESTClient(), "StorageClassList"
	case "roles":
		return client.RbacV1().RESTClient(), "RoleList"
	case "rolebindings":
		return client.RbacV1().RESTClient(), "RoleBindingList"
	case "clusterroles":
		return client.RbacV1().RESTClient(), "ClusterRoleList"
	case "clusterrolebindings":
		return client.RbacV1().RESTClient(), "ClusterRoleBindingList"
	case "deployments":
		return client.AppsV1().RESTClient(), "DeploymentList"
	case "statefulsets":
		return client.AppsV1().RESTClient(), "StatefulSetList"
	case "daemonsets":
		return client.AppsV1().RESTClient(), "DaemonSetList"
	case "replicasets":
		return client.AppsV1().RESTClient(), "ReplicaSetList"
	case "jobs":
		return client.BatchV1().RESTClient(), "JobList"
	case "cronjobs":
		return client.BatchV1().RESTClient(), "CronJobList"
	case "ingresses":
		return client.NetworkingV1().RESTClient(), "IngressList"
	case "networkpolicies":
		return client.NetworkingV1().RESTClient(), "NetworkPolicyList"
	case "horizontalpodautoscalers":
		return client.AutoscalingV2().RESTClient(), "HorizontalPodAutoscalerList"
	case "poddisruptionbudgets":
		return client.PolicyV1().RESTClient(), "PodDisruptionBudgetList"
	case "endpointslices":
		return client.DiscoveryV1().RESTClient(), "EndpointSliceList"
	default:
		return nil, ""
	}
}

// A plain struct{} also accepts JSON null. A null list element must not
// inflate a dashboard count. Validate the shape without retaining item data.
type countItem struct{}

func (*countItem) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || data[0] != '{' {
		return errors.New("invalid resource count item")
	}
	return nil
}

// Request metadata when supported. Even if the API returns a full list,
// skip decoding spec, status and all per-object metadata. An empty struct
// consumes no payload storage, and the response bytes die with this page.
func countMetadataPage(ctx context.Context, client rest.Interface, expected string, c countCheck, opts metav1.ListOptions) (int, string, error) {
	body, err := client.Get().NamespaceIfScoped(c.ns, c.ns != "").Resource(c.kind).
		VersionedParams(&opts, scheme.ParameterCodec).
		SetHeader("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1,application/json").
		Do(ctx).Raw()
	if err != nil {
		return 0, "", err
	}
	var page struct {
		metav1.TypeMeta
		Metadata metav1.ListMeta `json:"metadata"`
		Items    []countItem     `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return 0, "", err
	}
	partial := page.Kind == "PartialObjectMetadataList" && page.APIVersion == "meta.k8s.io/v1"
	full := page.Kind == expected && page.APIVersion == client.APIVersion().String()
	if (!partial && !full) || page.Items == nil {
		return 0, "", errors.New("unexpected resource count response")
	}
	return len(page.Items), page.Metadata.Continue, nil
}
