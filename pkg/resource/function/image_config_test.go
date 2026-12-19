// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package function

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	svcapitypes "github.com/aws-controllers-k8s/lambda-controller/apis/v1alpha1"
	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	corev1 "k8s.io/api/core/v1"
)

type imageConfigClient struct {
	function     svcsdktypes.FunctionConfiguration
	updates      []svcsdk.UpdateFunctionConfigurationInput
	imageError   *svcsdktypes.ImageConfigError
	rejectUpdate bool
}

func (c *imageConfigClient) Do(req *http.Request) (*http.Response, error) {
	body := []byte("{}")
	status := http.StatusOK
	header := http.Header{"Content-Type": {"application/json"}}
	switch {
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/functions/test"):
		config := c.function
		if c.imageError != nil {
			config.ImageConfigResponse = &svcsdktypes.ImageConfigResponse{Error: c.imageError}
		}
		var err error
		body, err = json.Marshal(svcsdk.GetFunctionOutput{Configuration: &config})
		if err != nil {
			return nil, err
		}
	case req.Method == http.MethodGet && (strings.HasSuffix(req.URL.Path, "/concurrency") ||
		strings.HasSuffix(req.URL.Path, "/code-signing-config")):
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/event-invoke-config"):
		status = http.StatusNotFound
		header.Set("X-Amzn-ErrorType", "ResourceNotFoundException")
	case req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/configuration"):
		var update svcsdk.UpdateFunctionConfigurationInput
		if err := json.NewDecoder(req.Body).Decode(&update); err != nil {
			return nil, err
		}
		c.updates = append(c.updates, update)
		if c.rejectUpdate {
			status = http.StatusConflict
			header.Set("X-Amzn-ErrorType", "ResourceConflictException")
			break
		}
		if update.Description != nil {
			c.function.Description = update.Description
		}
		if update.ImageConfig != nil {
			c.function.ImageConfigResponse = &svcsdktypes.ImageConfigResponse{ImageConfig: update.ImageConfig}
		}
	default:
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func TestFunctionImageConfig(t *testing.T) {
	existing := &svcsdktypes.ImageConfigResponse{ImageConfig: &svcsdktypes.ImageConfig{
		EntryPoint:       []string{"/app", "serve"},
		Command:          []string{"one", "two"},
		WorkingDirectory: aws.String("/app"),
	}}
	unavailable := &svcsdktypes.ImageConfigResponse{Error: &svcsdktypes.ImageConfigError{
		ErrorCode: aws.String("AccessDeniedException"),
	}}
	for _, tc := range []struct {
		name        string
		zip         bool
		response    *svcsdktypes.ImageConfigResponse
		desired     *svcapitypes.ImageConfig
		description *string
		paths       []string
		wantImage   *svcsdktypes.ImageConfig
		wantUnknown bool
	}{
		{
			name:        "change entry point and description",
			response:    existing,
			description: aws.String("after"),
			desired:     &svcapitypes.ImageConfig{EntryPoint: aws.StringSlice([]string{"/other"})},
			paths:       []string{"Spec.Description", "Spec.ImageConfig.EntryPoint", "Spec.ImageConfig.Command", "Spec.ImageConfig.WorkingDirectory"},
			wantImage:   &svcsdktypes.ImageConfig{EntryPoint: []string{"/other"}},
		},
		{
			name:      "first override on an existing image",
			desired:   &svcapitypes.ImageConfig{WorkingDirectory: aws.String("/work")},
			paths:     []string{"Spec.ImageConfig.WorkingDirectory"},
			wantImage: &svcsdktypes.ImageConfig{WorkingDirectory: aws.String("/work")},
		},
		{
			name:     "reorder arguments",
			response: existing,
			desired: &svcapitypes.ImageConfig{
				EntryPoint:       aws.StringSlice([]string{"serve", "/app"}),
				Command:          aws.StringSlice([]string{"two", "one"}),
				WorkingDirectory: aws.String("/app"),
			},
			paths: []string{"Spec.ImageConfig.EntryPoint", "Spec.ImageConfig.Command"},
			wantImage: &svcsdktypes.ImageConfig{
				EntryPoint:       []string{"serve", "/app"},
				Command:          []string{"two", "one"},
				WorkingDirectory: aws.String("/app"),
			},
		},
		{
			name:      "explicitly clear overrides",
			response:  existing,
			desired:   &svcapitypes.ImageConfig{},
			paths:     []string{"Spec.ImageConfig.EntryPoint", "Spec.ImageConfig.Command", "Spec.ImageConfig.WorkingDirectory"},
			wantImage: &svcsdktypes.ImageConfig{},
		},
		{
			name:        "omitted configuration is unmanaged",
			response:    existing,
			description: aws.String("after"),
			paths:       []string{"Spec.Description"},
		},
		{
			name:    "Zip function ignores declared image overrides",
			zip:     true,
			desired: &svcapitypes.ImageConfig{Command: aws.StringSlice([]string{"main.handler"})},
		},
		{
			name:    "empty overrides converge",
			desired: &svcapitypes.ImageConfig{},
			response: &svcsdktypes.ImageConfigResponse{ImageConfig: &svcsdktypes.ImageConfig{
				Command: []string{}, EntryPoint: []string{}, WorkingDirectory: aws.String(""),
			}},
		},
		{
			name:        "explicit reset with no prior image configuration hash",
			response:    unavailable,
			desired:     &svcapitypes.ImageConfig{},
			description: aws.String("after"),
			paths:       []string{"Spec.Description", "Spec.ImageConfig"},
			wantImage:   &svcsdktypes.ImageConfig{},
			wantUnknown: true,
		},
		{
			name:     "unavailable unmanaged overrides leave sync to the runtime",
			response: unavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packageType := svcsdktypes.PackageTypeImage
			code := &svcapitypes.FunctionCode{ImageURI: aws.String("image:v1")}
			if tc.zip {
				packageType = svcsdktypes.PackageTypeZip
				code = &svcapitypes.FunctionCode{S3Bucket: aws.String("bucket"), S3Key: aws.String("function.zip")}
			}
			client := &imageConfigClient{function: svcsdktypes.FunctionConfiguration{
				FunctionName:        aws.String("test"),
				PackageType:         packageType,
				State:               svcsdktypes.StateActive,
				Description:         aws.String("before"),
				ImageConfigResponse: tc.response,
			}}
			rm := newTestResourceManager(client)
			desired := &resource{&svcapitypes.Function{Spec: svcapitypes.FunctionSpec{
				Name:        client.function.FunctionName,
				PackageType: aws.String(string(packageType)),
				Code:        code,
				Description: client.function.Description,
				ImageConfig: tc.desired,
			}}}
			if tc.description != nil {
				desired.ko.Spec.Description = tc.description
			}
			read := func() *resource {
				t.Helper()
				latest, err := rm.ReadOne(t.Context(), desired)
				if err != nil {
					t.Fatal(err)
				}
				return rm.concreteResource(latest)
			}
			latest := read()
			synced := ackcondition.Synced(latest)
			if tc.wantUnknown {
				if synced == nil || synced.Status != corev1.ConditionUnknown || aws.ToString(synced.Reason) != "ImageConfigUnavailable" {
					t.Fatalf("expected ResourceSynced=Unknown with reason ImageConfigUnavailable, got %+v", synced)
				}
				if msg := aws.ToString(synced.Message); !strings.Contains(msg, "spec.imageConfig") {
					t.Fatalf("sync condition must identify the unverified spec field: %q", msg)
				}
			} else if synced != nil {
				t.Fatalf("unexpected ResourceSynced condition on read: %+v", synced)
			}
			delta := newResourceDelta(desired, latest)
			if len(delta.Differences) != len(tc.paths) {
				diffs, _ := json.Marshal(delta.Differences)
				t.Fatalf("got %s, want differences at %v", diffs, tc.paths)
			}
			for _, path := range tc.paths {
				if !delta.DifferentAt(path) {
					t.Fatalf("missing difference at %s", path)
				}
			}
			if len(tc.paths) == 0 {
				return
			}
			_, err := rm.Update(t.Context(), desired, latest, delta)
			if tc.wantImage != nil {
				if err != nil {
					t.Fatalf("expected an accepted image update, got %v", err)
				}
			} else if !errors.Is(err, ErrFunctionUpdating) {
				t.Fatalf("expected a requeue after the configuration update, got %v", err)
			}
			if len(client.updates) != 1 {
				t.Fatalf("got %d configuration updates, want 1", len(client.updates))
			}
			update := client.updates[0]
			if !reflect.DeepEqual(update.ImageConfig, tc.wantImage) || !reflect.DeepEqual(update.Description, tc.description) {
				t.Fatalf("unexpected configuration update: ImageConfig=%+v, Description=%q", update.ImageConfig, aws.ToString(update.Description))
			}
			if delta := newResourceDelta(desired, read()); delta.DifferentAt("Spec") {
				diffs, _ := json.Marshal(delta.Differences)
				t.Fatalf("unexpected differences on the next read: %s", diffs)
			}
		})
	}
}

func TestReadImageConfigForAdoption(t *testing.T) {
	client := &imageConfigClient{function: svcsdktypes.FunctionConfiguration{
		FunctionName: aws.String("test"), PackageType: svcsdktypes.PackageTypeImage,
		ImageConfigResponse: &svcsdktypes.ImageConfigResponse{ImageConfig: &svcsdktypes.ImageConfig{
			Command: []string{"handler"}, EntryPoint: []string{"/app", "serve"}, WorkingDirectory: aws.String("/work"),
		}},
	}}
	rm := newTestResourceManager(client)
	rm.cfg.FeatureGates = featuregate.FeatureGates{featuregate.ResourceAdoption: {Enabled: true}}
	desired := &resource{&svcapitypes.Function{}}
	desired.ko.Annotations = map[string]string{ackv1alpha1.AnnotationAdoptionPolicy: "adopt"}
	if err := desired.PopulateResourceFromAnnotation(map[string]string{"name": "test"}); err != nil {
		t.Fatal(err)
	}
	read, err := rm.ReadOne(t.Context(), desired)
	if err != nil {
		t.Fatal(err)
	}
	latest := rm.concreteResource(read)
	want := &svcapitypes.ImageConfig{
		Command: aws.StringSlice([]string{"handler"}), EntryPoint: aws.StringSlice([]string{"/app", "serve"}), WorkingDirectory: aws.String("/work"),
	}
	if !reflect.DeepEqual(latest.ko.Spec.ImageConfig, want) {
		t.Fatalf("adoption would import %+v, want %+v", latest.ko.Spec.ImageConfig, want)
	}
	if desired.ko.Spec.ImageConfig != nil || newResourceDelta(desired, latest).DifferentAt("Spec.ImageConfig") {
		t.Fatal("observing overrides must leave an omitted declaration unmanaged")
	}
	for _, tc := range []struct {
		policy                 string
		managed, adopted, gate bool
	}{
		{policy: "adopt-or-create", gate: true}, {gate: true}, {policy: "adopt"},
		{policy: "adopt", managed: true, gate: true}, {policy: "adopt", adopted: true, gate: true},
	} {
		desired.ko.Annotations = map[string]string{ackv1alpha1.AnnotationAdoptionPolicy: tc.policy}
		desired.ko.Finalizers = nil
		if tc.managed {
			desired.ko.Finalizers = []string{FinalizerString}
		}
		if tc.adopted {
			desired.ko.Annotations[ackv1alpha1.AnnotationAdopted] = "true"
		}
		rm.cfg.FeatureGates[featuregate.ResourceAdoption] = featuregate.Feature{Enabled: tc.gate}
		read, err := rm.ReadOne(t.Context(), desired)
		if err != nil || rm.concreteResource(read).ko.Spec.ImageConfig != nil {
			t.Fatalf("unexpected image import for %+v: %v", tc, err)
		}
	}
}

func TestRecordObservedImageConfigAfterConcurrentEdit(t *testing.T) {
	f := &svcapitypes.Function{}
	f.Spec.PackageType = aws.String("Image")
	f.Spec.ImageConfig = &svcapitypes.ImageConfig{WorkingDirectory: aws.String("/new-edit")}
	observed := &svcapitypes.ImageConfig{WorkingDirectory: aws.String("/observed")}
	f.Status.ImageConfigResponse = &svcapitypes.ImageConfigResponse{ImageConfig: observed}
	recordObservedImageConfig(f)
	if got := f.Annotations[imageConfigHashAnnotation]; got != imageConfigHash(observed) {
		t.Fatalf("recorded the new spec before Lambda had applied it: %s", got)
	}
}

func TestUnreadableImageConfigWithIgnoredOverrides(t *testing.T) {
	client := &imageConfigClient{
		function:   svcsdktypes.FunctionConfiguration{FunctionName: aws.String("test"), PackageType: svcsdktypes.PackageTypeImage},
		imageError: &svcsdktypes.ImageConfigError{ErrorCode: aws.String("AccessDeniedException")},
	}
	rm := newTestResourceManager(client)
	rm.cfg.FeatureGates = featuregate.FeatureGates{featuregate.IgnoreFieldDrift: {Enabled: true}}
	desired := &resource{&svcapitypes.Function{Spec: svcapitypes.FunctionSpec{
		Name: client.function.FunctionName, PackageType: aws.String("Image"), ImageConfig: &svcapitypes.ImageConfig{},
	}}}
	for _, tc := range []struct{ path, reason string }{
		{"spec.imageConfig.command", "ImageConfigPartiallyManaged"},
		{"spec.imageConfig.command, spec.imageConfig", ""},
	} {
		desired.ko.Annotations = map[string]string{ackv1alpha1.AnnotationIgnoreFieldDrift: tc.path}
		read, err := rm.ReadOne(t.Context(), desired)
		if err != nil {
			t.Fatal(err)
		}
		latest := rm.concreteResource(read)
		reason := ""
		if c := ackcondition.Synced(latest); c != nil {
			reason = aws.ToString(c.Reason)
		}
		if reason != tc.reason || newResourceDelta(desired, latest).DifferentAt("Spec.ImageConfig") {
			t.Fatalf("ignored path %q: reason %q, differences %+v", tc.path, reason, newResourceDelta(desired, latest).Differences)
		}
	}
}

func TestUpdateWhileImageConfigIsUnreadable(t *testing.T) {
	client := &imageConfigClient{function: svcsdktypes.FunctionConfiguration{
		FunctionName: aws.String("test"), PackageType: svcsdktypes.PackageTypeImage,
		ImageConfigResponse: &svcsdktypes.ImageConfigResponse{ImageConfig: &svcsdktypes.ImageConfig{Command: []string{"a", "b"}}},
	}}
	desired := &resource{&svcapitypes.Function{Spec: svcapitypes.FunctionSpec{
		Name: client.function.FunctionName, PackageType: aws.String("Image"),
		ImageConfig: &svcapitypes.ImageConfig{Command: aws.StringSlice([]string{"a", "b"})},
	}}}
	// Each reconcile starts with only the persisted status and fresh conditions.
	reconcile := func(wantWrite bool) {
		t.Helper()
		rm := newTestResourceManager(client)
		ackcondition.Clear(desired)
		read, err := rm.ReadOne(t.Context(), desired)
		if err != nil {
			t.Fatal(err)
		}
		latest := rm.concreteResource(read)
		synced := ackcondition.Synced(latest)
		if client.imageError != nil && desired.ko.Spec.ImageConfig != nil {
			if synced == nil || synced.Status != corev1.ConditionUnknown {
				t.Fatalf("unreadable configuration should remain unverified: %+v", synced)
			}
		} else if synced != nil {
			t.Fatalf("unexpected sync condition on read: %+v", synced)
		}
		delta := newResourceDelta(desired, latest)
		if delta.DifferentAt("Spec") != wantWrite {
			t.Fatalf("expected a write: %t, got differences %+v", wantWrite, delta.Differences)
		}
		result := read
		if wantWrite {
			count := len(client.updates)
			result, err = rm.Update(t.Context(), desired, latest, delta)
			if len(client.updates) != count+1 {
				t.Fatal("expected one configuration request")
			}
			if client.rejectUpdate {
				var conflict *svcsdktypes.ResourceConflictException
				if !errors.As(err, &conflict) {
					t.Fatalf("expected a rejected update, got %v", err)
				}
			} else if err != nil && !errors.Is(err, ErrFunctionUpdating) {
				t.Fatal(err)
			}
		}
		if err == nil {
			// The runtime patches returned metadata on success and after late initialization.
			result, err = rm.LateInitialize(t.Context(), result)
			if err != nil && !errors.Is(err, ErrFunctionUpdating) {
				t.Fatal(err)
			}
			desired.ko.Annotations = result.MetaObject().GetAnnotations()
		}
		desired.SetStatus(result)
	}

	reconcile(false)
	client.imageError = &svcsdktypes.ImageConfigError{ErrorCode: aws.String("AccessDeniedException")}
	reconcile(false)

	desired.ko.Spec.ImageConfig.Command = aws.StringSlice([]string{"b", "a"})
	client.rejectUpdate = true
	reconcile(true)
	client.rejectUpdate = false
	reconcile(true)
	if got := client.updates[1].ImageConfig; got == nil || !reflect.DeepEqual(got.Command, []string{"b", "a"}) {
		t.Fatalf("expected the retried command change, got %+v", got)
	}
	reconcile(false)

	desired.ko.Spec.Description = aws.String("new description")
	reconcile(true)
	if got := client.updates[2]; got.ImageConfig != nil || aws.ToString(got.Description) != "new description" {
		t.Fatalf("unrelated edit resent the overrides or lost the description: %+v", got)
	}
	desired.ko.Spec.ImageConfig = &svcapitypes.ImageConfig{}
	reconcile(true)
	if got := client.updates[3].ImageConfig; !reflect.DeepEqual(got, &svcsdktypes.ImageConfig{}) {
		t.Fatalf("expected an explicit reset, got %+v", got)
	}
	desired.ko.Spec.ImageConfig.Command = []*string{}
	desired.ko.Spec.ImageConfig.WorkingDirectory = aws.String("")
	reconcile(false)

	client.imageError = nil
	client.function.ImageConfigResponse = &svcsdktypes.ImageConfigResponse{ImageConfig: &svcsdktypes.ImageConfig{Command: []string{"drift"}}}
	reconcile(true)
	reconcile(false)

	desired.ko.Spec.ImageConfig = nil
	reconcile(false)
	if _, ok := desired.ko.Annotations[imageConfigHashAnnotation]; ok {
		t.Fatal("an unmanaged configuration retained its hash")
	}
}
