/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1beta1

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// rawObject returns obj as an admission request carries it.
func rawObject(t *testing.T, obj runtime.Object) runtime.RawExtension {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal %T: %v", obj, err)
	}
	return runtime.RawExtension{Raw: raw}
}

// TestValidatingWebhooks_WrongKind: the validators take a concrete type, so a
// request that carries another kind must be refused while it is decoded: an
// error response, never an admission and never a panic.
func TestValidatingWebhooks_WrongKind(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	typeMeta := func(kind string) metav1.TypeMeta {
		return metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: kind}
	}
	other := &Host{TypeMeta: typeMeta("Host"), ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	name := metav1.ObjectMeta{Name: "right"}

	for _, tc := range []struct {
		name    string
		webhook *admission.Webhook
		right   runtime.Object
	}{
		{"Provider", admission.WithValidator(scheme, &ProviderCustomValidator{}),
			&Provider{TypeMeta: typeMeta("Provider"), ObjectMeta: name, Spec: ProviderSpec{Type: ProviderTypeVSphere}}},
		{"VirtualMachine", admission.WithValidator(scheme, &VirtualMachineValidator{}),
			&VirtualMachine{TypeMeta: typeMeta("VirtualMachine"), ObjectMeta: name}},
		{"VMClass", admission.WithValidator(scheme, &VMClassDiskSizeValidator{}),
			&VMClass{TypeMeta: typeMeta("VMClass"), ObjectMeta: name}},
		{"VMClone", admission.WithValidator(scheme, &VMCloneCustomizationValidator{}),
			&VMClone{TypeMeta: typeMeta("VMClone"), ObjectMeta: name}},
		{"HostPool", admission.WithValidator(scheme, &HostPoolValidator{}),
			&HostPool{TypeMeta: typeMeta("HostPool"), ObjectMeta: name}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handle := func(op admissionv1.Operation, old, updated runtime.Object) admission.Response {
				req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
					UID: "1", Operation: op, Object: rawObject(t, updated)}}
				if old != nil {
					req.OldObject = rawObject(t, old)
				}
				return tc.webhook.Handle(context.Background(), req)
			}
			if resp := handle(admissionv1.Create, nil, tc.right); !resp.Allowed {
				t.Fatalf("create of the right kind must be admitted, got %+v", resp.Result)
			}
			if resp := handle(admissionv1.Update, tc.right, tc.right); !resp.Allowed {
				t.Fatalf("update of the right kind must be admitted, got %+v", resp.Result)
			}
			for what, resp := range map[string]admission.Response{
				"create":             handle(admissionv1.Create, nil, other),
				"update, new object": handle(admissionv1.Update, tc.right, other),
				"update, old object": handle(admissionv1.Update, other, tc.right),
			} {
				if resp.Allowed || resp.Result == nil || resp.Result.Code != http.StatusBadRequest {
					t.Errorf("%s of another kind must be a %d error, got allowed=%v result=%+v",
						what, http.StatusBadRequest, resp.Allowed, resp.Result)
				}
			}
		})
	}
}
