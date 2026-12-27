package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Field names under `descriptors` intentionally use the snake_case of the
// envoyproxy/ratelimit configuration file, so existing files can be pasted in as-is.

// RateLimitPolicy mirrors `rate_limit` of an envoyproxy/ratelimit descriptor.
type RateLimitPolicy struct {
	// +kubebuilder:validation:Enum=second;minute;hour;day
	// +optional
	Unit string `json:"unit,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	RequestsPerUnit uint32 `json:"requests_per_unit,omitempty"`
	// +optional
	Unlimited bool `json:"unlimited,omitempty"`
	// +optional
	Name string `json:"name,omitempty"`
	// +optional
	Replaces []RateLimitReplace `json:"replaces,omitempty"`
}

type RateLimitReplace struct {
	Name string `json:"name"`
}

// Descriptor mirrors an envoyproxy/ratelimit descriptor, extended with `dynamic`.
type Descriptor struct {
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
	// +optional
	Value string `json:"value,omitempty"`
	// +optional
	RateLimit *RateLimitPolicy `json:"rate_limit,omitempty"`
	// +optional
	ShadowMode bool `json:"shadow_mode,omitempty"`
	// +optional
	DetailedMetric bool `json:"detailed_metric,omitempty"`
	// +optional
	Dynamic *Dynamic `json:"dynamic,omitempty"`
	// Structural CRD schemas cannot be recursive, so nested descriptors are
	// schemaless and validated by the controller instead.
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Descriptors []Descriptor `json:"descriptors,omitempty"`
}

// Dynamic makes `rate_limit.requests_per_unit` follow schedules and metrics.
type Dynamic struct {
	// +kubebuilder:validation:Minimum=0
	Min uint32 `json:"min"`
	// +kubebuilder:validation:Minimum=1
	Max uint32 `json:"max"`
	// +optional
	Schedules []Schedule `json:"schedules,omitempty"`
	// +optional
	Feedback []Feedback `json:"feedback,omitempty"`
	// +optional
	Behavior Behavior `json:"behavior,omitempty"`
}

// Schedule is active from each `start` occurrence until the following `end` occurrence.
type Schedule struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// IANA time zone name. Defaults to UTC.
	// +optional
	Timezone string `json:"timezone,omitempty"`
	// Standard 5-field cron expression.
	Start string `json:"start"`
	// Standard 5-field cron expression.
	End             string `json:"end"`
	RequestsPerUnit uint32 `json:"requestsPerUnit"`
}

// Feedback is a metric signal that can only lower the planned value.
// Exactly one of prometheus or datadog must be set.
type Feedback struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +optional
	Prometheus *PrometheusSource `json:"prometheus,omitempty"`
	// +optional
	Datadog *DatadogSource `json:"datadog,omitempty"`
	// Brake while the signal is above this value. Decimal string, e.g. "0.70".
	Target string `json:"target"`
	// Recover while the signal is below this value. Must not exceed target.
	RecoverBelow string `json:"recoverBelow"`
}

type PrometheusSource struct {
	Address string `json:"address"`
	// Must evaluate to exactly one sample.
	Query string `json:"query"`
}

type DatadogSource struct {
	// e.g. datadoghq.com, ap1.datadoghq.com. Requests go to https://api.<site>.
	// +optional
	Site string `json:"site,omitempty"`
	// Overrides the URL derived from site (proxies, tests).
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// Secret in the CR's namespace with keys `api-key` and `app-key`.
	CredentialsSecretRef SecretRef `json:"credentialsSecretRef"`
	// Must return exactly one series.
	Query string `json:"query"`
	// Time range queried, ending now. Defaults to 5m.
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`
}

type SecretRef struct {
	Name string `json:"name"`
}

type Behavior struct {
	// Multiplier applied per evaluation while braking. Defaults to "0.8".
	// +optional
	DecreaseFactor string `json:"decreaseFactor,omitempty"`
	// Added per evaluation while recovering. Defaults to "0.05".
	// +optional
	IncreaseStep string `json:"increaseStep,omitempty"`
	// Defaults to 30s; values below 10s are raised to 10s because ratelimit
	// reloads its whole configuration on every update.
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`
	// Defaults to 3m.
	// +optional
	StaleAfter *metav1.Duration `json:"staleAfter,omitempty"`
	// Planned resets the brake to 1 (reviewed value); Hold keeps the last brake.
	// +kubebuilder:validation:Enum=Planned;Hold
	// +optional
	OnStale string `json:"onStale,omitempty"`
	// Compute and report brakes without applying them.
	// +optional
	DryRun bool `json:"dryRun,omitempty"`
}

type RateLimitConfigSpec struct {
	// +kubebuilder:validation:MinLength=1
	Domain string `json:"domain"`
	// +kubebuilder:validation:MinItems=1
	Descriptors []Descriptor `json:"descriptors"`
}

type FeedbackStatus struct {
	Name string `json:"name"`
	// +optional
	Value string `json:"value,omitempty"`
	Brake string `json:"brake"`
	// +optional
	LastSuccessTime *metav1.Time `json:"lastSuccessTime,omitempty"`
	// +optional
	Stale bool `json:"stale,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

type DescriptorStatus struct {
	// Slash-separated key=value path from the top-level descriptor.
	Path            string `json:"path"`
	Planned         uint32 `json:"planned"`
	RequestsPerUnit uint32 `json:"requestsPerUnit"`
	// +optional
	ActiveSchedule string `json:"activeSchedule,omitempty"`
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	LastEvaluationTime *metav1.Time `json:"lastEvaluationTime,omitempty"`
	// +optional
	Feedback []FeedbackStatus `json:"feedback,omitempty"`
}

type RateLimitConfigStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Effective []DescriptorStatus `json:"effective,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rlc
// +kubebuilder:printcolumn:name="Domain",type=string,JSONPath=`.spec.domain`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type RateLimitConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RateLimitConfigSpec   `json:"spec,omitempty"`
	Status RateLimitConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RateLimitConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RateLimitConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RateLimitConfig{}, &RateLimitConfigList{})
}
