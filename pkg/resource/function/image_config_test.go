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
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	corev1 "k8s.io/api/core/v1"
)

type imageConfigClient struct {
	function svcsdktypes.FunctionConfiguration
	updates  []svcsdk.UpdateFunctionConfigurationInput
}

func (c *imageConfigClient) Do(req *http.Request) (*http.Response, error) {
	body := []byte("{}")
	status := http.StatusOK
	header := http.Header{"Content-Type": {"application/json"}}
	switch {
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/functions/test"):
		var err error
		body, err = json.Marshal(svcsdk.GetFunctionOutput{Configuration: &c.function})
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
			name:        "unavailable declared overrides set sync unknown and allow unrelated updates",
			response:    unavailable,
			desired:     &svcapitypes.ImageConfig{WorkingDirectory: aws.String("/app")},
			description: aws.String("after"),
			paths:       []string{"Spec.Description"},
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
					t.Fatalf("sync condition must identify the deferred spec field: %q", msg)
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
			if !errors.Is(err, ErrFunctionUpdating) {
				t.Fatalf("expected requeue after update, got %v", err)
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
			if tc.wantUnknown {
				client.function.ImageConfigResponse = nil
				recovered := read()
				recoveryDelta := newResourceDelta(desired, recovered)
				if ackcondition.Synced(recovered) != nil ||
					!recoveryDelta.DifferentAt("Spec.ImageConfig.WorkingDirectory") {
					t.Fatal("expected the deferred override to reconcile once Lambda returned a readable configuration")
				}
				if _, err := rm.Update(t.Context(), desired, recovered, recoveryDelta); !errors.Is(err, ErrFunctionUpdating) {
					t.Fatalf("expected requeue after applying the deferred override, got %v", err)
				}
				if newResourceDelta(desired, read()).DifferentAt("Spec.ImageConfig") {
					t.Fatal("deferred image configuration did not converge after recovery")
				}
			}
		})
	}
}

func TestCompareImageConfigOmitted(t *testing.T) {
	delta := ackcompare.NewDelta()
	compareImageConfig(delta, nil, &svcapitypes.ImageConfig{WorkingDirectory: aws.String("/app")})
	if len(delta.Differences) != 0 {
		t.Fatalf("omitted imageConfig must leave observed overrides unmanaged: %+v", delta.Differences)
	}
}
