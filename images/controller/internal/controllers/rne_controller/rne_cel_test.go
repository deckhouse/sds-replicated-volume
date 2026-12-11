/*
Copyright 2026 Flant JSC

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

// This file runs the CEL rules of the generated ReplicatedNodeEviction CRD. The CRD sits in
// crds/newcontrolplane/, outside every Go module, so it cannot be embedded with go:embed and is
// read from disk (the sanctioned exception in go-tests.mdc). Run hack/generate_code.sh after
// changing the kubebuilder markers in api/v1alpha1/rne_types.go.

package rnecontroller

import (
	"context"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

const generatedRNECRDPath = "../../../../../crds/newcontrolplane/storage.deckhouse.io_replicatednodeevictions.yaml"

// loadRNEStructural loads the generated ReplicatedNodeEviction CRD and returns the structural
// schema of the whole object.
func loadRNEStructural() *structuralschema.Structural {
	GinkgoHelper()

	data, err := os.ReadFile(generatedRNECRDPath)
	Expect(err).NotTo(HaveOccurred(), "read generated CRD %q", generatedRNECRDPath)

	var crd apiextensionsv1.CustomResourceDefinition
	Expect(yaml.Unmarshal(data, &crd)).To(Succeed(), "unmarshal CRD")
	var v1Schema *apiextensionsv1.JSONSchemaProps
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Schema != nil && crd.Spec.Versions[i].Schema.OpenAPIV3Schema != nil {
			v1Schema = crd.Spec.Versions[i].Schema.OpenAPIV3Schema
			break
		}
	}
	Expect(v1Schema).NotTo(BeNil(), "CRD has no openAPIV3Schema")

	var internalSchema apiextensions.JSONSchemaProps
	Expect(apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v1Schema, &internalSchema, nil)).
		To(Succeed(), "convert schema to internal")

	structural, err := structuralschema.NewStructural(&internalSchema)
	Expect(err).NotTo(HaveOccurred(), "build structural schema")
	return structural
}

var _ = Describe("ReplicatedNodeEviction CEL rules", func() {
	var validate func(newObj, oldObj *v1alpha1.ReplicatedNodeEviction) string

	BeforeEach(func() {
		structural := loadRNEStructural()
		// isResourceRoot=true: the name rule sits on the object itself and reads metadata.name.
		validator := schemacel.NewValidator(structural, true, celconfig.PerCallLimit)
		Expect(validator).NotTo(BeNil())

		toUnstructured := func(o *v1alpha1.ReplicatedNodeEviction) map[string]interface{} {
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
			Expect(err).NotTo(HaveOccurred())
			return m
		}

		validate = func(newObj, oldObj *v1alpha1.ReplicatedNodeEviction) string {
			var old interface{}
			if oldObj != nil {
				old = toUnstructured(oldObj)
			}
			errs, _ := validator.Validate(context.Background(), field.NewPath(""), structural,
				toUnstructured(newObj), old, celconfig.RuntimeCELCostBudget)
			if len(errs) == 0 {
				return ""
			}
			return errs.ToAggregate().Error()
		}
	})

	rne := func(name, nodeName string) *v1alpha1.ReplicatedNodeEviction {
		return &v1alpha1.ReplicatedNodeEviction{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: nodeName},
		}
	}

	It("accepts a request named after its node", func() {
		Expect(validate(rne("worker-2", "worker-2"), nil)).To(BeEmpty())
	})

	It("rejects a request whose name differs from spec.nodeName", func() {
		Expect(validate(rne("evict-worker-2", "worker-2"), nil)).
			To(ContainSubstring("metadata.name must be equal to spec.nodeName"))
	})

	It("accepts an update that keeps spec.nodeName", func() {
		Expect(validate(rne("worker-2", "worker-2"), rne("worker-2", "worker-2"))).To(BeEmpty())
	})

	It("rejects changing spec.nodeName", func() {
		Expect(validate(rne("worker-2", "worker-3"), rne("worker-2", "worker-2"))).
			To(ContainSubstring("nodeName is immutable"))
	})
})
