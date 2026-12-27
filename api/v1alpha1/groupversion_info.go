// Package v1alpha1 contains API Schema definitions for the autopilot v1alpha1 API group.
// +kubebuilder:object:generate=true
// +groupName=ratelimit-autopilot.mugioka.github.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// The API group is a placeholder until the project owns a domain (design doc, Open questions Q1).
	GroupVersion = schema.GroupVersion{Group: "ratelimit-autopilot.mugioka.github.io", Version: "v1alpha1"}

	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	AddToScheme = SchemeBuilder.AddToScheme
)
