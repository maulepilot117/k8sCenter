package change

import (
	"errors"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func constraintExample(t *testing.T) (contract.WorkloadConstraints, *unstructured.Unstructured, *unstructured.Unstructured) {
	t.Helper()
	c := contract.WorkloadConstraints{
		Namespace: "team", Deployment: "web", Service: "entry", ServiceAccount: "runner",
		Images: []string{"example/web:1"}, Ports: []int32{80, 8080},
		MaxReplicas: 2, MaxCPUMillis: 200, MaxMemoryBytes: 128 << 20,
	}
	dep, svc := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	if err := dep.UnmarshalJSON([]byte(`{
		"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web","namespace":"team"},
		"spec":{"replicas":2,"selector":{"matchLabels":{"app.kubernetes.io/name":"web"}},
			"template":{"metadata":{"labels":{"app.kubernetes.io/name":"web"}},
				"spec":{"serviceAccountName":"runner","automountServiceAccountToken":false,
					"containers":[{"name":"web","image":"example/web:1","ports":[{"containerPort":8080}],
						"resources":{"requests":{"cpu":"100m","memory":"64Mi"},"limits":{"cpu":"200m","memory":"128Mi"}}}]}}}
	}`)); err != nil {
		t.Fatal(err)
	}
	if err := svc.UnmarshalJSON([]byte(`{
		"apiVersion":"v1","kind":"Service","metadata":{"name":"entry","namespace":"team"},
		"spec":{"type":"ClusterIP","selector":{"app.kubernetes.io/name":"web"},"ports":[{"port":80,"targetPort":8080}]}
	}`)); err != nil {
		t.Fatal(err)
	}
	return c, dep, svc
}

func TestWorkloadConstraints(t *testing.T) {
	c, dep, svc := constraintExample(t)
	check := func(t *testing.T, obj *unstructured.Unstructured, wantValid bool) {
		t.Helper()
		for _, admitted := range []bool{false, true} {
			err := validateWorkload(c, obj, admitted)
			if (wantValid && err != nil) || (!wantValid && !errors.Is(err, ErrInvalid)) {
				t.Fatalf("admitted=%v want valid=%v got %v", admitted, wantValid, err)
			}
		}
	}
	check(t, dep, true)
	check(t, svc, true)
	images := c.Images
	c.Images = nil
	check(t, dep, false)
	c.Images = images
	type fields = map[string]any
	spec := dep.Object["spec"].(fields)
	template := spec["template"].(fields)
	pod := template["spec"].(fields)
	containers := pod["containers"].([]any)
	container := containers[0].(fields)
	resources := container["resources"].(fields)
	resources["limits"].(fields)["cpu"] = 0.2
	check(t, dep, true)
	resources["limits"].(fields)["cpu"] = "200m"
	service := svc.Object["spec"].(fields)
	port := service["ports"].([]any)[0].(fields)
	for _, tc := range []struct {
		name   string
		obj    *unstructured.Unstructured
		target fields
		key    string
		value  any
	}{
		{"unknown", dep, dep.Object, "extension", true},
		{"wrong GVK", dep, dep.Object, "apiVersion", "apps/v1beta1"},
		{"missing namespace", dep, dep.Object["metadata"].(fields), "namespace", ""},
		{"generated name", dep, dep.Object["metadata"].(fields), "generateName", "web-"},
		{"owner", dep, dep.Object["metadata"].(fields), "ownerReferences", []any{fields{"name": "other"}}},
		{"unmanaged name", dep, dep.Object["metadata"].(fields), "name", "other"},
		{"selector expression", dep, spec["selector"].(fields), "matchExpressions", []any{fields{"key": "any", "operator": "Exists"}}},
		{"extra label", dep, template["metadata"].(fields)["labels"].(fields), "access", "admin"},
		{"annotation", dep, template["metadata"].(fields), "annotations", fields{"inject": "yes"}},
		{"replicas", dep, spec, "replicas", int64(3)},
		{"replica overflow", dep, spec, "replicas", int64(1)<<32 + 1},
		{"paused", dep, spec, "paused", true},
		{"sidecar", dep, pod, "containers", []any{container, container}},
		{"init container", dep, pod, "initContainers", containers},
		{"host networking", dep, pod, "hostNetwork", true},
		{"token", dep, pod, "automountServiceAccountToken", true},
		{"omitted token flag", dep, pod, "automountServiceAccountToken", nil},
		{"account", dep, pod, "serviceAccountName", "default"},
		{"legacy account", dep, pod, "serviceAccount", "default"},
		{"pod identity", dep, pod, "securityContext", fields{"runAsUser": int64(0)}},
		{"mount", dep, pod, "volumes", []any{fields{"hostPath": fields{"path": "/"}}}},
		{"pull secret", dep, pod, "imagePullSecrets", []any{fields{"name": "s"}}},
		{"image", dep, container, "image", "example/web:10"},
		{"privileged", dep, container, "securityContext", fields{"privileged": true}},
		{"capabilities", dep, container, "securityContext", fields{"capabilities": fields{"add": []any{"SYS_ADMIN"}}}},
		{"command", dep, container, "command", []any{"sh"}},
		{"secret", dep, container, "envFrom", []any{fields{"secretRef": fields{"name": "s"}}}},
		{"case variant", dep, container, "Env", []any{fields{"name": "USER"}}},
		{"host port", dep, container["ports"].([]any)[0].(fields), "hostPort", int64(8080)},
		{"missing requests", dep, resources, "requests", nil},
		{"excess request", dep, resources["requests"].(fields), "cpu", "201m"},
		{"zero request", dep, resources["requests"].(fields), "memory", "0"},
		{"excess memory", dep, resources["limits"].(fields), "memory", "129Mi"},
		{"exponent", dep, resources["limits"].(fields), "cpu", "1e2147483647"},
		{"sub-milli CPU", dep, resources["requests"].(fields), "cpu", "0.5m"},
		{"overflow", dep, resources["limits"].(fields), "cpu", "18446744073709551616"},
		{"extended resource", dep, resources["limits"].(fields), "vendor.com/gpu", "1"},
		{"unsafe service", svc, service, "type", "NodePort"},
		{"external IP", svc, service, "externalIPs", []any{"10.0.0.1"}},
		{"headless", svc, service, "clusterIP", "None"},
		{"empty selector", svc, service, "selector", fields{}},
		{"wildcard selector", svc, service, "selector", fields{"app.kubernetes.io/name": "*"}},
		{"node port", svc, port, "nodePort", int64(30000)},
		{"UDP", svc, port, "protocol", "UDP"},
		{"undeclared port", svc, port, "port", int64(81)},
		{"bad target", svc, port, "targetPort", int64(22)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous, present := tc.target[tc.key]
			tc.target[tc.key] = tc.value
			defer func() {
				if present {
					tc.target[tc.key] = previous
				} else {
					delete(tc.target, tc.key)
				}
			}()
			check(t, tc.obj, false)
		})
	}
}

func TestWorkloadAdmissionDefaults(t *testing.T) {
	c, dep, svc := constraintExample(t)
	type fields = map[string]any
	for _, obj := range []*unstructured.Unstructured{dep, svc} {
		obj.SetUID("live")
		obj.SetResourceVersion("8")
		obj.SetGeneration(1)
		obj.Object["status"] = fields{}
		obj.Object["metadata"].(fields)["managedFields"] = []any{fields{"manager": "kubectl", "operation": "Update"}}
	}
	dep.SetAnnotations(map[string]string{"deployment.kubernetes.io/revision": "1"})
	spec := dep.Object["spec"].(fields)
	spec["revisionHistoryLimit"] = int64(10)
	spec["progressDeadlineSeconds"] = int64(600)
	spec["strategy"] = fields{"type": "RollingUpdate", "rollingUpdate": fields{"maxSurge": "25%", "maxUnavailable": "25%"}}
	spec["template"].(fields)["metadata"].(fields)["creationTimestamp"] = nil
	pod := spec["template"].(fields)["spec"].(fields)
	pod["serviceAccount"] = "runner"
	pod["securityContext"] = fields{}
	pod["restartPolicy"] = "Always"
	pod["dnsPolicy"] = "ClusterFirst"
	pod["schedulerName"] = "default-scheduler"
	pod["terminationGracePeriodSeconds"] = int64(30)
	container := pod["containers"].([]any)[0].(fields)
	container["imagePullPolicy"] = "IfNotPresent"
	container["terminationMessagePath"] = "/dev/termination-log"
	container["terminationMessagePolicy"] = "File"
	container["securityContext"] = fields{"allowPrivilegeEscalation": false, "runAsNonRoot": true, "capabilities": fields{"drop": []any{"ALL"}}, "seccompProfile": fields{"type": "RuntimeDefault"}}
	service := svc.Object["spec"].(fields)
	service["clusterIP"] = "10.0.0.5"
	service["clusterIPs"] = []any{"10.0.0.5"}
	service["ipFamilies"] = []any{"IPv4"}
	service["ipFamilyPolicy"] = "SingleStack"
	service["sessionAffinity"] = "None"
	service["internalTrafficPolicy"] = "Cluster"
	for _, obj := range []*unstructured.Unstructured{dep, svc} {
		if err := validateWorkload(c, obj, true); err != nil {
			t.Errorf("server defaults for %s: %v", obj.GetKind(), err)
		}
		if err := validateWorkload(c, obj, false); !errors.Is(err, ErrInvalid) {
			t.Errorf("submitted bookkeeping on %s accepted", obj.GetKind())
		}
		obj.SetAnnotations(map[string]string{"inject": "true"})
		if err := validateWorkload(c, obj, true); !errors.Is(err, ErrInvalid) {
			t.Errorf("annotation on %s accepted", obj.GetKind())
		}
	}
}

func TestWorkloadPair(t *testing.T) {
	c, dep, svc := constraintExample(t)
	if validatePair(dep, nil) != nil || validatePair(dep, svc) != nil || validatePair(nil, svc) == nil {
		t.Fatal("expected one Deployment and optional associated Service")
	}
	port := svc.Object["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)
	port["targetPort"] = int64(80)
	if validateWorkload(c, svc, false) != nil || !errors.Is(validatePair(dep, svc), ErrInvalid) {
		t.Fatal("allowlisted service target must also be declared on container")
	}
}

func TestWorkloadPreservesSecurity(t *testing.T) {
	c, base, svc := constraintExample(t)
	if !preservesSecurity(svc, svc) {
		t.Fatal("valid Service")
	}
	type fields = map[string]any
	for key, value := range map[string]any{
		"allowPrivilegeEscalation": false,
		"readOnlyRootFilesystem":   true,
		"runAsNonRoot":             true,
		"capabilities":             fields{"drop": []any{"ALL"}},
		"seccompProfile":           fields{"type": "RuntimeDefault"},
	} {
		hardened := base.DeepCopy()
		pod := hardened.Object["spec"].(fields)["template"].(fields)["spec"].(fields)
		container := pod["containers"].([]any)[0].(fields)
		for _, scope := range []fields{container, pod} {
			scope["securityContext"] = fields{key: value}
			if err := validateWorkload(c, hardened, true); err != nil {
				t.Fatalf("invalid hardening %s", key)
			}
			if !preservesSecurity(base, hardened) || !preservesSecurity(hardened, hardened) || preservesSecurity(hardened, base) {
				t.Errorf("did not preserve %s", key)
			}
			delete(scope, "securityContext")
			if key != "runAsNonRoot" && key != "seccompProfile" {
				break
			}
		}
	}
}
