package ai

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIStructured(t *testing.T) {
	const (
		deploy     = "apps/v1/deployments/dev/api/id"
		config     = "core/v1/configmaps/dev/api/id"
		object     = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","uid":"id","namespace":"dev","annotations":{"auth":"Bearer SYNTHETIC"},"labels":{"private":"hidden"}},"status":{"readyReplicas":1,"message":"hidden"},"spec":{"replicas":2,"template":{"spec":{"containers":[{"name":"api","env":[{"name":"TOKEN","value":"hidden"}],"image":"hidden","args":["hidden"],"resources":{"requests":{"memory":"32Mi","cpu":"100m","vendor/private":"hidden"}}}]}}}}`
		cm         = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"api","namespace":"dev","uid":"id"},"data":{"ui.theme":"blue","other":"hidden","password":"hidden"},"binaryData":{"binary":"hidden"}}`
		metaHealth = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","uid":"id","namespace":"dev"},"status":{"readyReplicas":1}}`
		spec       = `{"spec":{"replicas":2,"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"memory":"32Mi","cpu":"100m"}}}]}}}}`
		diff       = `{"before":` + object + `,"after":` + object + `}`
		graph      = `{"target":"` + deploy + `","nodeCount":2,"edgeCount":1}`
		key        = "configMap.data.ui.theme"
	)
	run := func(name, profile, kind, target, raw, want string, fields ...string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			scope := contract.Scope{Profile: profile, Fields: fields, Targets: []string{target}, Namespaces: []string{"dev"}}
			got, err := projectStructured(Source{Kind: kind, Target: target, Scope: scope, Raw: []byte(raw)})
			if want == "" {
				if err != errProjection || got != nil {
					t.Fatal("expected a constant error and no output")
				}
				return
			}
			var actual, expected any
			if err != nil || json.Unmarshal(got, &actual) != nil || json.Unmarshal([]byte(want), &expected) != nil || !reflect.DeepEqual(actual, expected) {
				t.Fatalf("got %s, %v, want %s", got, err, want)
			}
		})
	}
	run("restricted", "restricted", "object", deploy, object, metaHealth, "metadata", "status")
	run("balanced", "balanced", "object", deploy, object, spec, "workload")
	run("extended", "extended", "object", config, cm, `{"data":{"ui.theme":"blue"}}`, key)
	run("duplicate grant", "extended", "object", config, cm, `{"data":{"ui.theme":"blue"}}`, key, key)
	var fields []string
	var pairs []string
	for i := range 33 {
		k := "setting" + strconv.Itoa(i)
		fields = append(fields, "configMap.data."+k)
		pairs = append(pairs, `"`+k+`":"."`)
	}
	run("too many keys", "extended", "object", config, strings.Replace(cm, `"ui.theme":"blue"`, strings.Join(pairs, ","), 1), "", fields...)
	run("diff", "balanced", "diff", deploy, diff, `{"before":`+spec+`,"after":`+spec+`}`, "diff", "workload")
	run("restricted workload", "restricted", "object", deploy, object, "", "workload")
	run("restricted diff", "restricted", "diff", deploy, diff, "", "diff", "metadata")
	run("ungranted diff", "balanced", "diff", deploy, diff, "", "metadata")
	run("untyped diff", "extended", "diff", deploy, `{"before":"old","after":"new"}`, "", "diff", "metadata")
	run("foreign after", "extended", "diff", deploy, strings.Replace(diff, `"after":{"apiVersion":"apps/v1"`, `"after":{"apiVersion":"batch/v1"`, 1), "", "diff", "metadata")
	run("config profile", "balanced", "object", config, cm, "", key)
	run("wildcard", "extended", "object", config, cm, "", "configMap.data.*")
	run("credential key", "extended", "object", config, cm, "", "configMap.data.password")
	run("indirect access", "extended", "object", config, cm, "", "configMap.data.binary")
	run("multiple keys", "extended", "object", config, cm, `{"data":{"ui.theme":"blue","other":"hidden"}}`, key, "configMap.data.other")
	run("unsafe second key", "extended", "object", config, cm, "", key, "configMap.data.password")
	run("split credential", "extended", "object", config, strings.NewReplacer("blue", "word=hidden", `"other":"hidden"`, `"other":"pass"`).Replace(cm), "", key, "configMap.data.other")
	run("unsafe key in diff", "extended", "diff", config, `{"before":`+cm+`,"after":`+strings.Replace(cm, "blue", "password=hidden", 1)+`}`, "", "diff", key)
	run("unsafe value", "extended", "object", config, strings.Replace(cm, "blue", "Authorization: Bearer SYNTHETIC", 1), "", key)
	run("binary data", "extended", "object", config, strings.Replace(cm, `"blue"`, `[1,2]`, 1), "", key)
	run("secret", "extended", "object", config, strings.Replace(cm, "ConfigMap", "Secret", 1), "", "metadata", key)
	run("foreign GVR", "balanced", "object", "other/v1/deployments/dev/api/id", object, "", "metadata")
	run("wrong kind", "balanced", "object", "apps/v1/replicasets/dev/api/id", object, "", "metadata")
	run("foreign target", "balanced", "object", "apps/v1/deployments/dev/api/replaced", object, "", "metadata")
	run("malformed status", "balanced", "object", deploy, strings.Replace(object, `"readyReplicas":1`, `"readyReplicas":"hidden"`, 1), "", "status")
	run("wrong status kind", "restricted", "object", deploy, strings.Replace(object, `"readyReplicas":1`, `"phase":"Running"`, 1), "", "status")
	run("wrong workload kind", "balanced", "object", deploy, strings.Replace(object, `"replicas":2`, `"replicas":2,"parallelism":9`, 1), spec, "workload")
	run("unsafe container name", "balanced", "object", deploy, strings.Replace(object, `"name":"api","env"`, `"name":"password","env"`, 1), "", "workload")
	run("unknown phase", "restricted", "object", "core/v1/pods/dev/api/id", `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"api","namespace":"dev","uid":"id"},"status":{"phase":"hidden"}}`, "", "status")
	run("cronjob", "balanced", "object", "batch/v1/cronjobs/dev/api/id",
		`{"apiVersion":"batch/v1","kind":"CronJob","metadata":{"name":"api","namespace":"dev","uid":"id"},"spec":{"schedule":"hidden","jobTemplate":{"spec":{"parallelism":1,"template":{"spec":{"containers":[{"name":"job","command":["hidden"]}]}}}}}}`,
		`{"spec":{"jobTemplate":{"spec":{"parallelism":1,"template":{"spec":{"containers":[{"name":"job"}]}}}}}}`, "workload")
	run("malformed resource", "balanced", "object", deploy, strings.Replace(object, "32Mi", "hidden", 1), "", "workload")
	run("unknown", "balanced", "unknown", deploy, object, "", "unknown")
	for name, raw := range map[string]string{
		"trailing":        object + "{}",
		"duplicate":       strings.Replace(object, `"uid"`, `"u\u0069d":"foreign","uid"`, 1),
		"case collision":  strings.Replace(object, `"kind"`, `"Kind":"Secret","kind"`, 1),
		"invalid unicode": strings.Replace(object, "hidden", `\ud800`, 1),
		"depth":           strings.Replace(object, `"hidden"`, strings.Repeat("[", 40)+strings.Repeat("]", 40), 1),
		"breadth":         strings.Replace(object, `"hidden"`, "["+strings.Repeat("0,", 70000)+"1]", 1),
	} {
		run(name, "restricted", "object", deploy, raw, "", "metadata")
	}

	run("graph", "restricted", "graph", deploy, graph, `{"nodeCount":2,"edgeCount":1}`, "graph")
	run("metrics", "restricted", "metrics", deploy, `{"target":"`+deploy+`","cpuMilli":125,"memoryBytes":0}`, `{"cpuMilli":125,"memoryBytes":0}`, "metrics")
	run("event", "balanced", "event", deploy, `{"target":"`+deploy+`","type":"Warning","reason":"BackOff","count":2}`, `{"type":"Warning","reason":"BackOff","count":2}`, "event")
	run("check", "extended", "check", deploy, `{"target":"`+deploy+`","name":"liveness","status":"pass"}`, `{"name":"liveness","status":"pass"}`, "check")
	run("foreign graph", "restricted", "graph", deploy, strings.Replace(graph, "dev", "prod", 1), "", "graph")
	run("ungranted graph", "restricted", "graph", deploy, graph, "", "status")
	run("negative graph", "restricted", "graph", deploy, strings.Replace(graph, ":2", ":-2", 1), "", "graph")
	run("raw graph", "restricted", "graph", deploy, strings.Replace(graph, "}", `,"nodes":["hidden"]}`, 1), "", "graph")
	run("free text check", "extended", "check", deploy, `{"target":"`+deploy+`","name":"Bearer SYNTHETIC","status":"pass"}`, "", "check")
}
