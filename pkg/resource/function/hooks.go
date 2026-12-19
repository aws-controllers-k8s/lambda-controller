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
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	svcapitypes "github.com/aws-controllers-k8s/lambda-controller/apis/v1alpha1"
	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrt "github.com/aws-controllers-k8s/runtime/pkg/runtime"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

var (
	ErrFunctionPending           = errors.New("function in 'Pending' state, cannot be modified or deleted")
	ErrFunctionDeleting          = errors.New("function in 'Deleting' state, cannot be modified or deleted")
	ErrSourceImageDoesNotExist   = errors.New("source image does not exist")
	ErrCannotSetFunctionCSC      = errors.New("cannot set function code signing config when package type is Image")
	ErrCodeSigningNotAvailable   = errors.New("code signing is not available in this region")
	ErrCannotModifyTenancyConfig = errors.New("tenancy config cannot be modified after function creation")
	ErrFunctionUpdating          = errors.New("function update issued; requeueing to refresh status and apply any deferred change")
)

var (
	requeueWaitWhilePending = ackrequeue.NeededAfter(
		ErrFunctionPending,
		5*time.Second,
	)
	requeueWaitWhileDeleting = ackrequeue.NeededAfter(
		ErrFunctionDeleting,
		5*time.Second,
	)
	requeueWaitWhileSourceImageDoesNotExist = ackrequeue.NeededAfter(
		ErrSourceImageDoesNotExist,
		1*time.Minute,
	)
	requeueAfterFunctionUpdate = ackrequeue.NeededAfter(
		ErrFunctionUpdating,
		5*time.Second,
	)
)

// isFunctionPending returns true if the supplied Lambda Function is in a pending
// state
func isFunctionPending(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	state := *r.ko.Status.State
	return state == string(svcapitypes.State_Pending)
}

// isFunctionDeleting returns true if the supplied Lambda Function is in the
// process of being deleted
func isFunctionDeleting(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	state := *r.ko.Status.State
	return state == string(svcapitypes.State_Deleting)
}

// customUpdateFunction patches each of the resource properties in the backend AWS
// service API and returns a new resource with updated fields.
func (rm *resourceManager) customUpdateFunction(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (*resource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateFunction")
	defer exit(err)

	updatedStatusResource := rm.concreteResource(desired.DeepCopy())
	updatedStatusResource.SetStatus(latest)
	if isFunctionPending(latest) {
		return updatedStatusResource, requeueWaitWhilePending
	}

	if delta.DifferentAt("Spec.Tags") {
		err = rm.updateFunctionTags(ctx, latest, desired)
		if err != nil {
			return updatedStatusResource, err
		}
	}
	if delta.DifferentAt("Spec.ReservedConcurrentExecutions") {
		err = rm.updateFunctionConcurrency(ctx, desired)
		if err != nil {
			return updatedStatusResource, err
		}
	}
	if delta.DifferentAt("Spec.FunctionEventInvokeConfig") {
		err = rm.syncFunctionEventInvokeConfig(ctx, desired)
		if err != nil {
			return updatedStatusResource, err
		}
	}
	if delta.DifferentAt("Spec.CodeSigningConfigARN") {
		if desired.ko.Spec.PackageType != nil && *desired.ko.Spec.PackageType == "Image" &&
			desired.ko.Spec.CodeSigningConfigARN != nil && *desired.ko.Spec.CodeSigningConfigARN != "" {
			return updatedStatusResource, ackerr.NewTerminalError(ErrCannotSetFunctionCSC)
		} else {
			err = rm.updateFunctionCodeSigningConfig(ctx, desired)
			if err != nil {
				return updatedStatusResource, err
			}
		}
	}
	if delta.DifferentAt("Spec.TenancyConfig") {
		return updatedStatusResource, ackerr.NewTerminalError(ErrCannotModifyTenancyConfig)
	}

	codeUpdate := delta.DifferentAt("Spec.Code.ImageURI") ||
		delta.DifferentAt("Spec.Code.SHA256") ||
		delta.DifferentAt("Spec.Architectures")

	configUpdate := delta.DifferentExcept(
		"Spec.Code",
		"Spec.Architectures",
		"Spec.Tags",
		"Spec.ReservedConcurrentExecutions",
		"Spec.FunctionEventInvokeConfig",
		"Spec.CodeSigningConfigARN",
		"Spec.TenancyConfig",
	)

	// Only try to update Spec.Code or Spec.Configuration at once. It is
	// not correct to sequentially call UpdateFunctionConfiguration and
	// UpdateFunctionCode because both of them can put the function in a
	// Pending state.
	switch {
	case codeUpdate:
		err = rm.updateFunctionCode(ctx, desired, delta, latest)
		if err != nil {
			if strings.Contains(err.Error(), "Provide a valid source image.") {
				return updatedStatusResource, requeueWaitWhileSourceImageDoesNotExist
			} else {
				return updatedStatusResource, err
			}
		}
	case configUpdate:
		err = rm.updateFunctionConfiguration(ctx, desired, delta)
		if err != nil {
			return updatedStatusResource, err
		}
		if image := desired.ko.Spec.ImageConfig; image != nil && delta.DifferentAt("Spec.ImageConfig") {
			// A successful return lets the runtime persist the annotation before requeuing.
			rememberImageConfig(updatedStatusResource.ko, image)
			if ackcondition.Synced(updatedStatusResource) == nil {
				ackcondition.SetSynced(updatedStatusResource, corev1.ConditionFalse,
					aws.String("Waiting to verify the updated image configuration."), aws.String(imageConfigUpdating))
			}
			return updatedStatusResource, nil
		}
	}

	// Force a requeue to both refresh Function status and apply any deferred field updates.
	return updatedStatusResource, requeueAfterFunctionUpdate
}

// updateFunctionConfiguration calls the UpdateFunctionConfiguration to edit a
// specific lambda function configuration.
func (rm *resourceManager) updateFunctionConfiguration(
	ctx context.Context,
	desired *resource,
	delta *ackcompare.Delta,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateFunctionConfiguration")
	defer exit(err)

	dspec := desired.ko.Spec
	input := &svcsdk.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(*dspec.Name),
	}

	if delta.DifferentAt("Spec.DeadLetterConfig") {
		deadLetterConfig := &svcsdktypes.DeadLetterConfig{}
		if dspec.DeadLetterConfig != nil {
			deadLetterConfigCopy := dspec.DeadLetterConfig.DeepCopy()
			deadLetterConfig.TargetArn = deadLetterConfigCopy.TargetARN
		}
		input.DeadLetterConfig = deadLetterConfig
	}

	if delta.DifferentAt("Spec.DurableConfig") {
		if dspec.DurableConfig != nil {
			durableConfig := &svcsdktypes.DurableConfig{}
			if dspec.DurableConfig.ExecutionTimeout != nil {
				if *dspec.DurableConfig.ExecutionTimeout > math.MaxInt32 || *dspec.DurableConfig.ExecutionTimeout < math.MinInt32 {
					return fmt.Errorf("error: field ExecutionTimeout is of type int32")
				}
				durableConfig.ExecutionTimeout = aws.Int32(int32(*dspec.DurableConfig.ExecutionTimeout))
			}
			if dspec.DurableConfig.RetentionPeriodInDays != nil {
				if *dspec.DurableConfig.RetentionPeriodInDays > math.MaxInt32 || *dspec.DurableConfig.RetentionPeriodInDays < math.MinInt32 {
					return fmt.Errorf("error: field RetentionPeriodInDays is of type int32")
				}
				durableConfig.RetentionPeriodInDays = aws.Int32(int32(*dspec.DurableConfig.RetentionPeriodInDays))
			}
			input.DurableConfig = durableConfig
		}
	}

	if delta.DifferentAt("Spec.Description") {
		if dspec.Description != nil {
			input.Description = aws.String(*dspec.Description)
		} else {
			input.Description = aws.String("")
		}
	}

	if delta.DifferentAt("Spec.Environment") {
		environment := &svcsdktypes.Environment{}
		if dspec.Environment != nil {
			environmentCopy := dspec.Environment.DeepCopy()
			environment.Variables = make(map[string]string)
			for k, v := range environmentCopy.Variables {
				environment.Variables[k] = *v
			}
		}
		input.Environment = environment
	}

	if delta.DifferentAt("Spec.EphemeralStorage") {
		ephemeralStorage := &svcsdktypes.EphemeralStorage{}
		if dspec.EphemeralStorage != nil {
			ephemeralStorageCopy := dspec.EphemeralStorage.DeepCopy()
			ephemeralStorage.Size = aws.Int32(int32(*ephemeralStorageCopy.Size))
		}
		input.EphemeralStorage = ephemeralStorage
	}

	if delta.DifferentAt("Spec.FileSystemConfigs") {
		fileSystemConfigs := []svcsdktypes.FileSystemConfig{}
		if len(dspec.FileSystemConfigs) > 0 {
			for _, elem := range dspec.FileSystemConfigs {
				elemCopy := elem.DeepCopy()
				fscElem := &svcsdktypes.FileSystemConfig{
					Arn:            elemCopy.ARN,
					LocalMountPath: elemCopy.LocalMountPath,
				}
				fileSystemConfigs = append(fileSystemConfigs, *fscElem)
			}
			input.FileSystemConfigs = fileSystemConfigs
		}
	}

	if delta.DifferentAt("Spec.Handler") {
		if dspec.Handler != nil {
			input.Handler = aws.String(*dspec.Handler)
		} else {
			input.Handler = aws.String("")
		}
	}

	if image := dspec.ImageConfig; image != nil && delta.DifferentAt("Spec.ImageConfig") {
		input.ImageConfig = &svcsdktypes.ImageConfig{WorkingDirectory: image.WorkingDirectory}
		if image.Command != nil {
			input.ImageConfig.Command = aws.ToStringSlice(image.Command)
		}
		if image.EntryPoint != nil {
			input.ImageConfig.EntryPoint = aws.ToStringSlice(image.EntryPoint)
		}
	}

	if delta.DifferentAt("Spec.KMSKeyARN") {
		if dspec.KMSKeyARN != nil {
			input.KMSKeyArn = aws.String(*dspec.KMSKeyARN)
		} else {
			input.KMSKeyArn = aws.String("")
		}
	}

	if delta.DifferentAt("Spec.Layers") {
		// Layers is always set, including when the desired spec has none left.
		// UpdateFunctionConfiguration only detaches the existing layers when it
		// receives an empty list; leaving the field nil makes Lambda keep them.
		layers := []string{}
		for _, iter := range dspec.Layers {
			var elem string = *iter
			layers = append(layers, elem)
		}
		input.Layers = layers
	}

	if delta.DifferentAt("Spec.LoggingConfig") {
		if dspec.LoggingConfig != nil {
			logConfig := &svcsdktypes.LoggingConfig{}
			if dspec.LoggingConfig.ApplicationLogLevel != nil {
				logConfig.ApplicationLogLevel = svcsdktypes.ApplicationLogLevel(*dspec.LoggingConfig.ApplicationLogLevel)
			}
			if dspec.LoggingConfig.LogFormat != nil {
				logConfig.LogFormat = svcsdktypes.LogFormat(*dspec.LoggingConfig.LogFormat)
			}
			if dspec.LoggingConfig.LogGroup != nil {
				logConfig.LogGroup = dspec.LoggingConfig.LogGroup
			}
			if dspec.LoggingConfig.SystemLogLevel != nil {
				logConfig.SystemLogLevel = svcsdktypes.SystemLogLevel(*dspec.LoggingConfig.SystemLogLevel)
			}
			input.LoggingConfig = logConfig
		}
	}

	if delta.DifferentAt("Spec.MemorySize") {
		if dspec.MemorySize != nil {
			input.MemorySize = aws.Int32(int32(*dspec.MemorySize))
		} else {
			input.MemorySize = aws.Int32(0)
		}
	}

	if delta.DifferentAt("Spec.Role") {
		if dspec.Role != nil {
			input.Role = aws.String(*dspec.Role)
		} else {
			input.Role = aws.String("")
		}
	}

	if delta.DifferentAt("Spec.Runtime") {
		if dspec.Runtime != nil {
			input.Runtime = svcsdktypes.Runtime(*dspec.Runtime)
		} else {
			input.Runtime = svcsdktypes.Runtime("")
		}
	}

	if delta.DifferentAt(("Spec.SnapStart")) {
		snapStart := &svcsdktypes.SnapStart{}
		if dspec.SnapStart != nil {
			snapStartCopy := dspec.SnapStart.DeepCopy()
			snapStart.ApplyOn = svcsdktypes.SnapStartApplyOn(*snapStartCopy.ApplyOn)
		}
		input.SnapStart = snapStart
	}

	if delta.DifferentAt("Spec.Timeout") {
		if dspec.Timeout != nil {
			input.Timeout = aws.Int32(int32(*dspec.Timeout))
		} else {
			input.Timeout = aws.Int32(0)
		}
	}

	if delta.DifferentAt("Spec.TracingConfig") {
		tracingConfig := &svcsdktypes.TracingConfig{}
		if dspec.TracingConfig != nil {
			tracingConfig.Mode = svcsdktypes.TracingMode(*dspec.TracingConfig.Mode)
		}
		input.TracingConfig = tracingConfig
	}

	if delta.DifferentAt("Spec.VPCConfig") {
		VPCConfig := &svcsdktypes.VpcConfig{}
		if dspec.VPCConfig != nil {
			vpcConfigCopy := dspec.VPCConfig.DeepCopy()
			VPCConfig.SubnetIds = make([]string, len(vpcConfigCopy.SubnetIDs))
			for i, elem := range vpcConfigCopy.SubnetIDs {
				VPCConfig.SubnetIds[i] = *elem
			}
			VPCConfig.SecurityGroupIds = make([]string, len(vpcConfigCopy.SecurityGroupIDs))
			for i, elem := range vpcConfigCopy.SecurityGroupIDs {
				VPCConfig.SecurityGroupIds[i] = *elem
			}
		}
		input.VpcConfig = VPCConfig
	}

	_, err = rm.sdkapi.UpdateFunctionConfiguration(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateFunctionConfiguration", err)
	return err
}

// updateFunctionsTags uses TagResource and UntagResource to add, remove and update
// a lambda function tags.
func (rm *resourceManager) updateFunctionTags(
	ctx context.Context,
	latest *resource,
	desired *resource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateFunctionTags")
	defer exit(err)

	added, removed, updated := compareMaps(latest.ko.Spec.Tags, desired.ko.Spec.Tags)

	// There is no api call to update tags, so we need to remove them and add them later
	// with their new values.
	if len(removed)+len(updated) > 0 {
		removeTags := []string{}
		for k := range updated {
			removeTags = append(removeTags, k)
		}
		for _, k := range removed {
			removeTags = append(removeTags, k)
		}
		input := &svcsdk.UntagResourceInput{
			Resource: (*string)(desired.ko.Status.ACKResourceMetadata.ARN),
			TagKeys:  removeTags,
		}
		_, err = rm.sdkapi.UntagResource(ctx, input)
		rm.metrics.RecordAPICall("UPDATE", "UntagResource", err)
		if err != nil {
			return err
		}
	}

	if len(updated)+len(added) > 0 {
		addedTags := map[string]string{}
		for k, v := range added {
			addedTags[k] = *v
		}
		for k, v := range updated {
			addedTags[k] = *v
		}

		input := &svcsdk.TagResourceInput{
			Resource: (*string)(desired.ko.Status.ACKResourceMetadata.ARN),
			Tags:     addedTags,
		}
		_, err = rm.sdkapi.TagResource(ctx, input)
		rm.metrics.RecordAPICall("UPDATE", "TagResource", err)
		if err != nil {
			return err
		}
	}

	return nil
}

// updateFunctionsCode calls UpdateFunctionCode to update a specific lambda
// function code.
func (rm *resourceManager) updateFunctionCode(
	ctx context.Context,
	desired *resource,
	delta *ackcompare.Delta,
	latest *resource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateFunctionCode")
	defer exit(err)

	dspec := desired.ko.Spec
	input := &svcsdk.UpdateFunctionCodeInput{
		FunctionName: aws.String(*dspec.Name),
	}

	if dspec.Architectures != nil {
		input.Architectures = make([]svcsdktypes.Architecture, len(dspec.Architectures))
		for i, elem := range dspec.Architectures {
			input.Architectures[i] = svcsdktypes.Architecture(*elem)
		}
	} else {
		input.Architectures = nil
	}

	if dspec.Code != nil {
		if delta.DifferentAt("Spec.Code.SHA256") && dspec.Code.SHA256 != nil {
			if dspec.Code.S3Key != nil {
				input.S3Key = aws.String(*dspec.Code.S3Key)
			}
			if dspec.Code.S3Bucket != nil {
				input.S3Bucket = aws.String(*dspec.Code.S3Bucket)
			}
			if dspec.Code.S3ObjectVersion != nil {
				input.S3ObjectVersion = aws.String(*dspec.Code.S3ObjectVersion)
			}
			if dspec.Code.ZipFile != nil {
				input.ZipFile = dspec.Code.ZipFile
			}
		} else if delta.DifferentAt("Spec.Code.ImageURI") && dspec.Code.ImageURI != nil {
			if dspec.Code.ImageURI != nil {
				input.ImageUri = aws.String(*dspec.Code.ImageURI)
			}

		} else { // We need to pass the latest code to Update API call,
			//if there is change in architecture and no change in Code
			if latest.ko.Spec.PackageType != nil && *latest.ko.Spec.PackageType == "Image" {
				input.ImageUri = latest.ko.Spec.Code.ImageURI
			} else if latest.ko.Spec.PackageType != nil && *latest.ko.Spec.PackageType == "Zip" {
				input.S3Bucket = latest.ko.Spec.Code.S3Bucket
				input.S3Key = latest.ko.Spec.Code.S3Key
			}
		}
	}

	_, err = rm.sdkapi.UpdateFunctionCode(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateFunctionCode", err)
	if err != nil {
		return err
	}

	return nil
}

// compareMaps compares two string to string maps and returns three outputs: a
// map of the new key/values observed, a list of the keys of the removed values
// and a map containing the updated keys and their new values.
func compareMaps(
	a map[string]*string,
	b map[string]*string,
) (added map[string]*string, removed []string, updated map[string]*string) {
	added = map[string]*string{}
	updated = map[string]*string{}
	visited := make(map[string]bool, len(a))
	for keyA, valueA := range a {
		valueB, found := b[keyA]
		if !found {
			removed = append(removed, keyA)
			continue
		}
		if *valueA != *valueB {
			updated[keyA] = valueB
		}
		visited[keyA] = true
	}
	for keyB, valueB := range b {
		_, found := a[keyB]
		if !found {
			added[keyB] = valueB
		}
	}
	return
}

func customPreCompare(
	delta *ackcompare.Delta,
	a *resource,
	b *resource,
) {
	compareImageConfig(delta, a.ko.Spec.ImageConfig, b.ko)

	// No need to compare difference in S3 Key/Bucket/ObjectVersion. As in sdkFind() there is a copy 'ko := r.ko.DeepCopy()'
	// of S3 Key/Bucket/ObjectVersion passed. This 'ko' then stores the values of latest S3 fields which API returns
	// and compares it with desired field values. Since the API doesn't return values of S3 fields, it doesn't
	// notice any changes between desired and latest, hence fails to recognize the update in the values.

	// To solve this we created a new field 'Code.SHA256' to store the hash value of deployment package. Any change
	// in hash value refers to change in S3 Key/Bucket/ObjectVersion and controller can recognize the change in
	// desired and latest value of 'Code.SHA256' and hence calls the update function.

	if ackcompare.HasNilDifference(a.ko.Spec.Code, b.ko.Spec.Code) {
		delta.Add("Spec.Code", a.ko.Spec.Code, b.ko.Spec.Code)
	} else if a.ko.Spec.Code != nil && b.ko.Spec.Code != nil {
		if a.ko.Spec.PackageType != nil && *a.ko.Spec.PackageType == "Zip" {
			if a.ko.Spec.Code.SHA256 != nil {
				if ackcompare.HasNilDifference(a.ko.Spec.Code.SHA256, b.ko.Status.CodeSHA256) {
					delta.Add("Spec.Code.SHA256", a.ko.Spec.Code.SHA256, b.ko.Status.CodeSHA256)
				} else if a.ko.Spec.Code.SHA256 != nil && b.ko.Status.CodeSHA256 != nil {
					if *a.ko.Spec.Code.SHA256 != *b.ko.Status.CodeSHA256 {
						delta.Add("Spec.Code.SHA256", a.ko.Spec.Code.SHA256, b.ko.Status.CodeSHA256)
					}
				}
			}
		}
	}
}

const (
	imageConfigHashAnnotation = "lambda.services.k8s.aws/image-config-hash"
	imageConfigUpdating       = "ImageConfigUpdating"
	imageConfigUnavailable    = "ImageConfigUnavailable"
)

func (rm *resourceManager) setObservedImageConfig(desired *resource, latest *svcapitypes.Function) {
	managed := desired.ko.Spec.ImageConfig != nil
	if !managed {
		// Only the initial adopt policy imports AWS values into an undeclared spec.
		if !rm.cfg.FeatureGates.IsEnabled(featuregate.ResourceAdoption) || ackrt.IsAdopted(desired) ||
			desired.ko.Annotations[ackv1alpha1.AnnotationAdoptionPolicy] != string(ackrt.AdoptionPolicy_Adopt) ||
			containsFinalizer(desired.ko, FinalizerString) {
			return
		}
	}
	image := latest.Status.ImageConfigResponse
	if image != nil && image.Error != nil {
		if managed {
			rm.setImageConfigUnavailable(&resource{latest})
		}
		return
	}

	latest.Spec.ImageConfig = nil
	if image != nil {
		latest.Spec.ImageConfig = image.ImageConfig.DeepCopy()
	}
	if managed && latest.Spec.ImageConfig == nil {
		latest.Spec.ImageConfig = &svcapitypes.ImageConfig{}
	}
}

func (rm *resourceManager) setImageConfigUnavailable(latest *resource) {
	reason := imageConfigUnavailable
	message := "Lambda could not return the image configuration. ACK can apply edits to spec.imageConfig and will retry verification. See status.imageConfigResponse.error for details."
	// Lambda replaces the whole block. Preserve any overrides owned elsewhere.
	if rm.cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) {
		for _, path := range ackrt.IgnoreFieldDriftPaths(latest) {
			switch strings.ToLower(path) {
			case "spec", "spec.imageconfig":
				return
			case "spec.imageconfig.command", "spec.imageconfig.entrypoint", "spec.imageconfig.workingdirectory":
				reason = "ImageConfigPartiallyManaged"
				message = "ACK needs a readable image configuration to preserve the overrides listed in services.k8s.aws/ignore-field-drift. See status.imageConfigResponse.error for details."
			}
		}
	}
	ackcondition.SetSynced(latest, corev1.ConditionUnknown, &message, &reason)
}

// LateInitialize persists this metadata on reads, including when no AWS update was needed.
func recordObservedImageConfig(latest *svcapitypes.Function) {
	if latest.Spec.ImageConfig == nil {
		delete(latest.Annotations, imageConfigHashAnnotation)
		return
	}
	if aws.ToString(latest.Spec.PackageType) != string(svcsdktypes.PackageTypeImage) {
		return
	}
	var observed *svcapitypes.ImageConfig
	if image := latest.Status.ImageConfigResponse; image != nil {
		if image.Error != nil {
			return
		}
		observed = image.ImageConfig
	}
	rememberImageConfig(latest, observed)
}

func rememberImageConfig(f *svcapitypes.Function, image *svcapitypes.ImageConfig) {
	if f.Annotations == nil {
		f.Annotations = make(map[string]string)
	}
	f.Annotations[imageConfigHashAnnotation] = imageConfigHash(image)
}

// Use the same empty defaults and argument order as the field comparison.
func imageConfigHash(image *svcapitypes.ImageConfig) string {
	if image == nil {
		image = &svcapitypes.ImageConfig{}
	}
	config := *image
	if aws.ToString(config.WorkingDirectory) == "" {
		config.WorkingDirectory = nil
	}
	data, _ := json.Marshal(config) // ImageConfig contains only strings and slices of strings.
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func compareImageConfig(delta *ackcompare.Delta, desired *svcapitypes.ImageConfig, latest *svcapitypes.Function) {
	if desired == nil || aws.ToString(latest.Spec.PackageType) != string(svcsdktypes.PackageTypeImage) {
		return
	}
	if image := latest.Status.ImageConfigResponse; image != nil && image.Error != nil {
		synced := ackcondition.Synced(&resource{latest})
		if synced != nil && aws.ToString(synced.Reason) == imageConfigUnavailable &&
			imageConfigHash(desired) != latest.Annotations[imageConfigHashAnnotation] {
			delta.Add("Spec.ImageConfig", desired, nil)
		}
		return
	}
	observed := latest.Spec.ImageConfig
	// Lambda can report no overrides as an absent or empty ImageConfig.
	if observed == nil {
		observed = &svcapitypes.ImageConfig{}
	}
	if !equality.Semantic.DeepEqual(desired.Command, observed.Command) {
		delta.Add("Spec.ImageConfig.Command", desired.Command, observed.Command)
	}
	if !equality.Semantic.DeepEqual(desired.EntryPoint, observed.EntryPoint) {
		delta.Add("Spec.ImageConfig.EntryPoint", desired.EntryPoint, observed.EntryPoint)
	}
	if aws.ToString(desired.WorkingDirectory) != aws.ToString(observed.WorkingDirectory) {
		delta.Add("Spec.ImageConfig.WorkingDirectory", desired.WorkingDirectory, observed.WorkingDirectory)
	}
}

// updateFunctionConcurrency calls `PutFunctionConcurrency` to update the fields
func (rm *resourceManager) updateFunctionConcurrency(
	ctx context.Context,
	desired *resource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateFunctionConcurrency")
	defer exit(err)

	dspec := desired.ko.Spec
	input := &svcsdk.PutFunctionConcurrencyInput{
		FunctionName: aws.String(*dspec.Name),
	}

	if desired.ko.Spec.ReservedConcurrentExecutions != nil {
		input.ReservedConcurrentExecutions = aws.Int32(int32(*desired.ko.Spec.ReservedConcurrentExecutions))
	} else {
		// Delete concurrency config if value is nil
		_, err = rm.sdkapi.DeleteFunctionConcurrency(ctx, &svcsdk.DeleteFunctionConcurrencyInput{
			FunctionName: aws.String(*dspec.Name),
		})
		rm.metrics.RecordAPICall("DELETE", "DeleteFunctionConcurrency", err)
		return err
	}

	_, err = rm.sdkapi.PutFunctionConcurrency(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "PutFunctionConcurrency", err)
	return err
}

// syncFunctionEventInvokeConfig calls `PutFunctionEventInvokeConfig` to update the fields
// or `DeleteFunctionEventInvokeConfig` is users removes the fields
func (rm *resourceManager) syncFunctionEventInvokeConfig(
	ctx context.Context,
	desired *resource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncEventInvokeConfig")
	defer exit(err)

	// Check if the user deleted the 'FunctionEventInvokeConfig' configuration
	// If yes, delete FunctionEventInvokeConfig
	if desired.ko.Spec.FunctionEventInvokeConfig == nil {
		input_delete := &svcsdk.DeleteFunctionEventInvokeConfigInput{
			FunctionName: aws.String(*desired.ko.Spec.Name),
		}
		_, err = rm.sdkapi.DeleteFunctionEventInvokeConfig(ctx, input_delete)
		rm.metrics.RecordAPICall("DELETE", "DeleteFunctionEventInvokeConfig", err)
		if err != nil {
			return err
		}
		return nil
	}

	dspec := desired.ko.Spec
	input := &svcsdk.PutFunctionEventInvokeConfigInput{
		FunctionName: aws.String(*dspec.Name),
	}

	if dspec.FunctionEventInvokeConfig.DestinationConfig != nil {
		destinations := &svcsdktypes.DestinationConfig{}
		if dspec.FunctionEventInvokeConfig.DestinationConfig.OnFailure != nil {
			destinations.OnFailure = &svcsdktypes.OnFailure{}
			if dspec.FunctionEventInvokeConfig.DestinationConfig.OnFailure.Destination != nil {
				destinations.OnFailure.Destination = aws.String(*dspec.FunctionEventInvokeConfig.DestinationConfig.OnFailure.Destination)
			}
		}
		if dspec.FunctionEventInvokeConfig.DestinationConfig.OnSuccess != nil {
			destinations.OnSuccess = &svcsdktypes.OnSuccess{}
			if dspec.FunctionEventInvokeConfig.DestinationConfig.OnSuccess.Destination != nil {
				destinations.OnSuccess.Destination = aws.String(*dspec.FunctionEventInvokeConfig.DestinationConfig.OnSuccess.Destination)
			}
		}
		input.DestinationConfig = destinations
	}
	if dspec.FunctionEventInvokeConfig.MaximumEventAgeInSeconds != nil {
		input.MaximumEventAgeInSeconds = aws.Int32(int32(*dspec.FunctionEventInvokeConfig.MaximumEventAgeInSeconds))
	}
	if dspec.FunctionEventInvokeConfig.MaximumRetryAttempts != nil {
		input.MaximumRetryAttempts = aws.Int32(int32(*dspec.FunctionEventInvokeConfig.MaximumRetryAttempts))
	}

	_, err = rm.sdkapi.PutFunctionEventInvokeConfig(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "SyncEventInvokeConfig", err)
	if err != nil {
		return err
	}
	return nil
}

// updateFunctionCodeSigningConfig calls PutFunctionCodeSigningConfig to update
// the code signing configuration
func (rm *resourceManager) updateFunctionCodeSigningConfig(
	ctx context.Context,
	desired *resource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateFunctionCodeSigningConfig")
	defer exit(err)

	if desired.ko.Spec.CodeSigningConfigARN == nil || *desired.ko.Spec.CodeSigningConfigARN == "" {
		return rm.deleteFunctionCodeSigningConfig(ctx, desired)
	}

	dspec := desired.ko.Spec
	input := &svcsdk.PutFunctionCodeSigningConfigInput{
		FunctionName:         aws.String(*dspec.Name),
		CodeSigningConfigArn: aws.String(*dspec.CodeSigningConfigARN),
	}

	_, err = rm.sdkapi.PutFunctionCodeSigningConfig(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "PutFunctionCodeSigningConfig", err)
	if err != nil {
		return err
	}
	return nil
}

// deleteFunctionCodeSigningConfig calls deleteFunctionCodeSigningConfig to update
// the code signing configuration
func (rm *resourceManager) deleteFunctionCodeSigningConfig(
	ctx context.Context,
	desired *resource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.deleteFunctionCodeSigningConfig")
	defer exit(err)

	dspec := desired.ko.Spec
	input := &svcsdk.DeleteFunctionCodeSigningConfigInput{
		FunctionName: aws.String(*dspec.Name),
	}

	_, err = rm.sdkapi.DeleteFunctionCodeSigningConfig(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "DeleteFunctionCodeSigningConfig", err)
	if err != nil {
		return err
	}
	return nil
}

// setFunctionConcurrency sets the concurrency fields
// for the Function resource
func (rm *resourceManager) setFunctionConcurrency(
	ctx context.Context,
	ko *svcapitypes.Function,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setFunctionConcurrency")
	defer exit(err)

	// Add nil checks for required fields
	if ko == nil || ko.Spec.Name == nil {
		return nil // Skip if required fields are not set
	}

	var getFunctionConcurrencyOutput *svcsdk.GetFunctionConcurrencyOutput
	getFunctionConcurrencyOutput, err = rm.sdkapi.GetFunctionConcurrency(
		ctx,
		&svcsdk.GetFunctionConcurrencyInput{
			FunctionName: ko.Spec.Name,
		},
	)
	rm.metrics.RecordAPICall("GET", "GetFunctionConcurrency", err)
	if err != nil {
		// If the concurrency config doesn't exist, don't return error
		var notFound *svcsdktypes.ResourceNotFoundException
		if errors.As(err, &notFound) {
			ko.Spec.ReservedConcurrentExecutions = nil
			return nil
		}
		return err
	}

	if getFunctionConcurrencyOutput != nil && getFunctionConcurrencyOutput.ReservedConcurrentExecutions != nil {
		ko.Spec.ReservedConcurrentExecutions = aws.Int64(int64(*getFunctionConcurrencyOutput.ReservedConcurrentExecutions))
	} else {
		ko.Spec.ReservedConcurrentExecutions = nil
	}

	return nil
}

// setFunctionCodeSigningConfig sets the code signing
// fields for the Function resource
func (rm *resourceManager) setFunctionCodeSigningConfig(
	ctx context.Context,
	ko *svcapitypes.Function,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setFunctionCodeSigningConfig")
	defer exit(err)

	// Add nil checks for required fields
	if ko == nil || ko.Spec.Name == nil {
		return nil // Skip if required fields are not set
	}

	var getFunctionCodeSigningConfigOutput *svcsdk.GetFunctionCodeSigningConfigOutput
	getFunctionCodeSigningConfigOutput, err = rm.sdkapi.GetFunctionCodeSigningConfig(
		ctx,
		&svcsdk.GetFunctionCodeSigningConfigInput{
			FunctionName: ko.Spec.Name,
		},
	)
	rm.metrics.RecordAPICall("GET", "GetFunctionCodeSigningConfig", err)
	if err != nil {
		if awsErr, ok := ackerr.AWSError(err); ok && awsErr.ErrorCode() == "AccessDeniedException" &&
			strings.Contains(awsErr.ErrorMessage(), "Unable to determine service/operation name to be authorized") {
			if ko.Spec.CodeSigningConfigARN != nil && *ko.Spec.CodeSigningConfigARN != "" {
				return ackerr.NewTerminalError(ErrCodeSigningNotAvailable)
			}
			return nil
		}
		return err
	}

	if getFunctionCodeSigningConfigOutput != nil && getFunctionCodeSigningConfigOutput.CodeSigningConfigArn != nil {
		ko.Spec.CodeSigningConfigARN = getFunctionCodeSigningConfigOutput.CodeSigningConfigArn
	}

	return nil
}

func (rm *resourceManager) setFunctionEventInvokeConfigFromResponse(
	ko *svcapitypes.Function,
	getFunctionEventInvokeConfigOutput *svcsdk.GetFunctionEventInvokeConfigOutput,
) {
	// creating FunctionEventInvokeConfig object to store the values returned from `Get` call
	cloudFunctionEventInvokeConfig := &svcapitypes.PutFunctionEventInvokeConfigInput{}
	if destinationConfig := getFunctionEventInvokeConfigOutput.DestinationConfig; destinationConfig != nil {
		// `GetFunctionEventInvokeConfig` always returns a non-nil
		// DestinationConfig with non-nil OnSuccess/OnFailure structs, even
		// when no destinations were ever configured (in which case their
		// Destination field is nil). Only surface the destination in the
		// spec when it was actually set, otherwise leave DestinationConfig
		// absent to match what the user configured.
		var onFailure *svcapitypes.OnFailure
		if destinationConfig.OnFailure != nil && destinationConfig.OnFailure.Destination != nil {
			onFailure = &svcapitypes.OnFailure{
				Destination: destinationConfig.OnFailure.Destination,
			}
		}
		var onSuccess *svcapitypes.OnSuccess
		if destinationConfig.OnSuccess != nil && destinationConfig.OnSuccess.Destination != nil {
			onSuccess = &svcapitypes.OnSuccess{
				Destination: destinationConfig.OnSuccess.Destination,
			}
		}
		if onFailure != nil || onSuccess != nil {
			cloudFunctionEventInvokeConfig.DestinationConfig = &svcapitypes.DestinationConfig{
				OnFailure: onFailure,
				OnSuccess: onSuccess,
			}
		}
	}
	if getFunctionEventInvokeConfigOutput.MaximumEventAgeInSeconds != nil {
		cloudFunctionEventInvokeConfig.MaximumEventAgeInSeconds = aws.Int64(int64(*getFunctionEventInvokeConfigOutput.MaximumEventAgeInSeconds))
	}
	if getFunctionEventInvokeConfigOutput.MaximumRetryAttempts != nil {
		cloudFunctionEventInvokeConfig.MaximumRetryAttempts = aws.Int64(int64(*getFunctionEventInvokeConfigOutput.MaximumRetryAttempts))
	}
	ko.Spec.FunctionEventInvokeConfig = cloudFunctionEventInvokeConfig

}

// setFunctionEventInvokeConfig sets the fields to set asynchronous invocation
// for Function resource
func (rm *resourceManager) setFunctionEventInvokeConfig(
	ctx context.Context,
	ko *svcapitypes.Function,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setFunctionEventInvokeConfig")
	defer exit(err)

	var getFunctionEventInvokeConfigOutput *svcsdk.GetFunctionEventInvokeConfigOutput
	getFunctionEventInvokeConfigOutput, err = rm.sdkapi.GetFunctionEventInvokeConfig(
		ctx,
		&svcsdk.GetFunctionEventInvokeConfigInput{
			FunctionName: ko.Spec.Name,
		},
	)
	rm.metrics.RecordAPICall("GET", "GetFunctionEventInvokeConfig", err)

	if err != nil {
		if awserr, ok := ackerr.AWSError(err); ok && (awserr.ErrorCode() == "EventInvokeConfigNotFoundException" || awserr.ErrorCode() == "ResourceNotFoundException") {
			ko.Spec.FunctionEventInvokeConfig = nil
		} else {
			return err
		}
	} else {
		rm.setFunctionEventInvokeConfigFromResponse(ko, getFunctionEventInvokeConfigOutput)
	}

	return nil
}

// setResourceAdditionalFields will describe the fields that are not return by
// API calls
func (rm *resourceManager) setResourceAdditionalFields(
	ctx context.Context,
	ko *svcapitypes.Function,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setResourceAdditionalFields")
	defer exit(err)

	// To set Function Concurrency for the function
	err = rm.setFunctionConcurrency(ctx, ko)
	if err != nil {
		return err
	}

	// To set Asynchronous Invocations for the function
	err = rm.setFunctionEventInvokeConfig(ctx, ko)
	if err != nil {
		return err
	}

	// To set Code Signing Config based on the PackageType for the function
	if ko.Spec.PackageType != nil && *ko.Spec.PackageType == "Zip" {
		err = rm.setFunctionCodeSigningConfig(ctx, ko)
		if err != nil {
			return err
		}
	}
	if ko.Spec.PackageType != nil && *ko.Spec.PackageType == "Image" &&
		ko.Spec.CodeSigningConfigARN != nil && *ko.Spec.CodeSigningConfigARN != "" {
		return ackerr.NewTerminalError(ErrCannotSetFunctionCSC)
	}

	return nil
}
