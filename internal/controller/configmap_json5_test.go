/*
Copyright 2026 Paperclip Inc.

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

package controller

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openclawv1alpha1 "github.com/paperclipinc/openclaw-operator/api/v1alpha1"
	"github.com/paperclipinc/openclaw-operator/internal/resources"
)

func TestNormalizeExternalConfigJSON5Unicode(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "BMP escape", input: `\u0041`, want: "A"},
		{name: "escape followed by a hex character", input: `\u0041A`, want: "AA"},
		{name: "surrogate pair", input: `\uD83D\uDE00`, want: "😀"},
		{name: "literal escape", input: `\\u0041`, want: `\u0041`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{messages: {responsePrefix: '` + tt.input + `',},}`)
			normalized, err := normalizeExternalConfig(input, resources.ConfigFormatJSON5)
			if err != nil {
				t.Fatal(err)
			}
			var config struct {
				Messages struct {
					ResponsePrefix string `json:"responsePrefix"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(normalized, &config); err != nil {
				t.Fatal(err)
			}
			if got := config.Messages.ResponsePrefix; got != tt.want {
				t.Errorf("responsePrefix = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReconcileConfigMapJSON5(t *testing.T) {
	const origin = "https://review.example.test"
	const explicitOrigin = "https://explicit.example.test"
	const loopback = "127.0.0.0/8"
	const extraProxy = "192.0.2.1"
	const separatorValues = "'first\u2028second', \"first\u2028second\", " +
		"'first\u2029second', \"first\u2029second\""
	for _, tt := range []struct {
		name                 string
		config               string
		wantOrigins          []string
		wantProxies          []string
		wantInvalid          bool
		wantTrustedProxyAuth bool
	}{
		{
			name: "enriches JSON5 and preserves other fields",
			config: `{
				// User-owned configuration.
				gateway: {mode: 'local',},
				example: {
					number: 0x10,
					largeHex: 0x10000000000000000,
					nonFinite: [NaN, Infinity, -Infinity,],
					unicode: ['\u0041', '\u0041A', '\uD83D\uDE00',],
					separators: [` + separatorValues + `],
				},
			}`,
			wantOrigins: []string{"http://127.0.0.1:18789", "http://localhost:18789", origin},
			wantProxies: []string{loopback},
		},
		{
			name: "preserves explicit origins and merges proxy entries",
			config: `{gateway: {
				auth: {mode: 'trusted-proxy',},
				trustedProxies: ['192.0.2.1',],
				controlUi: {allowedOrigins: ['https://explicit.example.test',],},
			}}`,
			wantOrigins:          []string{explicitOrigin},
			wantProxies:          []string{extraProxy, loopback},
			wantTrustedProxyAuth: true,
		},
		{name: "rejects decimal digit escape", config: `{messages: {responsePrefix: '\1'}}`, wantInvalid: true},
		{name: "rejects non-octal digit escape", config: `{messages: {responsePrefix: "\8"}}`, wantInvalid: true},
		{name: "rejects malformed JSON5", config: `{gateway: }`, wantInvalid: true},
		{name: "rejects non-object JSON5", config: `[1, 2,]`, wantInvalid: true},
		{
			name:        "rejects excessive JSON5 nesting",
			config:      "{values:" + strings.Repeat("[", 256) + "0" + strings.Repeat("]", 256) + "}",
			wantInvalid: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := openclawv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			external := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "external-config", Namespace: "default"},
				Data:       map[string]string{"custom.json5": tt.config},
			}
			instance := &openclawv1alpha1.OpenClawInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "instance", Namespace: external.Namespace},
			}
			instance.Spec.Config.Format = resources.ConfigFormatJSON5
			instance.Spec.Config.ConfigMapRef = &openclawv1alpha1.ConfigMapKeySelector{
				Name: external.Name,
				Key:  "custom.json5",
			}
			instance.Spec.Gateway.ControlUIOrigins = []string{origin}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(external).Build()
			reconciler := &OpenClawInstanceReconciler{Client: kubeClient, Scheme: scheme}

			reconcileErr := reconciler.reconcileConfigMap(t.Context(), instance, "test-token", nil)
			managed := &corev1.ConfigMap{}
			key := client.ObjectKey{Namespace: instance.Namespace, Name: resources.ConfigMapName(instance)}
			if tt.wantInvalid {
				if reconcileErr == nil {
					t.Fatal("expected reconciliation to reject invalid JSON5 configuration")
				}
				condition := meta.FindStatusCondition(instance.Status.Conditions, openclawv1alpha1.ConditionTypeConfigValid)
				if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "InvalidJSON5" {
					t.Fatalf("expected ConfigValid=False with InvalidJSON5, got %v", condition)
				}
				if err := kubeClient.Get(t.Context(), key, managed); !apierrors.IsNotFound(err) {
					t.Fatalf("expected no managed ConfigMap, got %v", err)
				}

				const previousConfig = `{"gateway":{"mode":"local"}}`
				previous := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
					Data:       map[string]string{"openclaw.json": previousConfig},
				}
				if err := kubeClient.Create(t.Context(), previous); err != nil {
					t.Fatal(err)
				}
				if err := reconciler.reconcileConfigMap(t.Context(), instance, "test-token", nil); err == nil {
					t.Fatal("expected reconciliation to reject invalid JSON5 with a managed ConfigMap")
				}
				if err := kubeClient.Get(t.Context(), key, managed); err != nil {
					t.Fatal(err)
				}
				if managed.Data["openclaw.json"] != previousConfig {
					t.Error("expected the last valid managed config to be preserved")
				}
				return
			}
			if reconcileErr != nil {
				t.Fatal(reconcileErr)
			}
			if err := kubeClient.Get(t.Context(), key, managed); err != nil {
				t.Fatal(err)
			}

			if trustedProxy := reconciler.isGatewayAuthTrustedProxy(t.Context(), instance); trustedProxy != tt.wantTrustedProxyAuth {
				t.Errorf("trusted-proxy auth detected = %v, want %v", trustedProxy, tt.wantTrustedProxyAuth)
			}

			var config struct {
				Gateway struct {
					TrustedProxies []string `json:"trustedProxies"`
					Auth           struct {
						Token string `json:"token"`
					} `json:"auth"`
					ControlUI struct {
						AllowedOrigins []string `json:"allowedOrigins"`
					} `json:"controlUi"`
				} `json:"gateway"`
				Example struct {
					Number     int        `json:"number"`
					LargeHex   float64    `json:"largeHex"`
					Unicode    []string   `json:"unicode"`
					Separators []string   `json:"separators"`
					NonFinite  []*float64 `json:"nonFinite"`
				} `json:"example"`
			}
			if err := json.Unmarshal([]byte(managed.Data["openclaw.json"]), &config); err != nil {
				t.Fatalf("managed config is not valid JSON: %v", err)
			}
			if got := config.Gateway.TrustedProxies; !slices.Equal(got, tt.wantProxies) {
				t.Errorf("trustedProxies = %v, want %v", got, tt.wantProxies)
			}
			if got := config.Gateway.ControlUI.AllowedOrigins; !slices.Equal(got, tt.wantOrigins) {
				t.Errorf("allowedOrigins = %v, want %v", got, tt.wantOrigins)
			}
			if tt.wantTrustedProxyAuth && config.Gateway.Auth.Token != "" {
				t.Error("trusted-proxy configuration must not contain a gateway token")
			}
			if tt.name == "enriches JSON5 and preserves other fields" {
				if config.Example.Number != 16 || config.Example.LargeHex != 0x1p64 || !slices.Equal(config.Example.NonFinite, []*float64{nil, nil, nil}) {
					t.Errorf("JSON5 numeric values did not normalize as expected: %+v", config.Example)
				}
				if want := []string{"A", "AA", "😀"}; !slices.Equal(config.Example.Unicode, want) {
					t.Errorf("stored Unicode values = %q, want %q", config.Example.Unicode, want)
				}
				wantSeparators := []string{"first\u2028second", "first\u2028second", "first\u2029second", "first\u2029second"}
				if !slices.Equal(config.Example.Separators, wantSeparators) {
					t.Errorf("stored separator values = %q, want %q", config.Example.Separators, wantSeparators)
				}
			}
		})
	}
}
