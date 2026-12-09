// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	solarv1alpha1 "go.opendefense.cloud/solar/api/solar/v1alpha1"
)

const (
	annotationJobName    = "solar.opendefense.cloud/job-name"
	annotationSecretName = "solar.opendefense.cloud/secret-name"

	// Condition types
	ConditionTypeJobScheduled = "JobScheduled"
	ConditionTypeJobSucceeded = "JobSucceeded"
	ConditionTypeJobFailed    = "JobFailed"

	ConditionTypeTaskCompleted = "TaskCompleted"
	ConditionTypeTaskFailed    = "TaskFailed"

	// Condition reasons
	ReasonDoesNotExist = "DoesNotExist"
	ReasonJobSucceeded = "JobSucceeded"
	ReasonJobFailed    = "JobFailed"
	ReasonJobScheduled = "JobScheduled"
)

// RenderTaskReconciler reconciles a RenderTask object.
// Each RenderTask carries its own BaseURL and PushSecretRef for the target registry.
type RenderTaskReconciler struct {
	client.Client
	Scheme              *runtime.Scheme
	Recorder            events.EventRecorder
	RendererImage       string
	RendererCommand     string
	RendererArgs        []string
	RendererCAConfigMap string
	// RendererImagePullSecrets is the list of Secret names that kubelets in
	// each RenderTask namespace should use to pull the renderer image. Each
	// name must reference an existing Secret of type
	// kubernetes.io/dockerconfigjson in the RenderTask's namespace.
	RendererImagePullSecrets []string
	// WatchNamespace restricts reconciliation to this namespace.
	// Should be empty in production (watches all namespaces).
	// Intended for use in integration tests only.
	// See: https://book.kubebuilder.io/reference/envtest#testing-considerations
	WatchNamespace string
}

//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=rendertasks,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=rendertasks/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=solar.opendefense.cloud,resources=rendertasks/finalizers,verbs=update
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves the current state of the cluster closer to the desired state
func (r *RenderTaskReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	ctrlResult := ctrl.Result{}

	log.V(1).Info("RenderTask is being reconciled", "req", req)

	if r.WatchNamespace != "" && req.Namespace != r.WatchNamespace {
		return ctrlResult, nil
	}

	// Fetch the RenderTask instance
	res := &solarv1alpha1.RenderTask{}
	if err := r.Get(ctx, req.NamespacedName, res); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrlResult, nil
		}

		return ctrlResult, fmt.Errorf("failed to get RenderTask: %w", err)
	}

	// RenderTask instance marked for deletion, stop reconciling
	if !res.DeletionTimestamp.IsZero() {
		log.V(1).Info("RenderTask is being deleted")
		r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "Deleting", "Delete", "RenderTask is being deleted, cleaning up secret and job")

		return ctrlResult, nil
	}

	// Check if renderjob has already completed successfully
	sc := apimeta.FindStatusCondition(res.Status.Conditions, ConditionTypeJobSucceeded)
	if sc != nil && sc.ObservedGeneration >= res.Generation && sc.Status == metav1.ConditionTrue {
		log.V(1).Info("RenderTask has already completed successfully, no further action needed")

		return ctrlResult, nil
	}

	// Determine the namespace for Jobs/Secrets — use the RenderTask's namespace
	jobNS := r.taskNamespace(res)

	// Check the Job first: an old Job's pods mount the config Secret by name and would pick up a new one.
	job := &batchv1.Job{}
	jobErr := r.Get(ctx, r.renderJobKey(res, jobNS), job)
	if jobErr != nil && !apierrors.IsNotFound(jobErr) {
		return ctrlResult, fmt.Errorf("failed to get job: %w", jobErr)
	}
	if jobErr == nil && !metav1.IsControlledBy(job, res) {
		return r.deleteLeftover(ctx, res, job)
	}

	// Reconcile Config Secret
	configSecret := &corev1.Secret{}
	err := r.Get(ctx, r.configSecretKey(res, jobNS), configSecret)
	if err == nil && !metav1.IsControlledBy(configSecret, res) {
		return r.deleteLeftover(ctx, res, configSecret)
	}
	if err != nil && apierrors.IsNotFound(err) {
		createdSecret, err := r.createConfigSecret(ctx, res, jobNS)
		if err != nil {
			r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "CreateSecretFailed", "CreateConfigSecret", "Failed to create config secret: %s", err)

			return ctrlResult, fmt.Errorf("failed to create secret: %w", err)
		}

		configSecret = createdSecret
	} else if err != nil {
		return ctrlResult, fmt.Errorf("failed to get config secret: %w", err)
	}

	// Resolve push secret from the RenderTask's PushSecretRef
	var pushSecret *corev1.Secret
	if res.Spec.PushSecretRef != nil {
		pushSecret = &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Name: res.Spec.PushSecretRef.Name, Namespace: jobNS}, pushSecret); err != nil {
			return ctrlResult, fmt.Errorf("failed to get push secret: %w", err)
		}
	}

	// Resolve source secret from the RenderTask's SourceSecretRef. It holds the
	// credentials for reading the OCM component the release is built from.
	var sourceSecret *corev1.Secret
	if res.Spec.SourceSecretRef != nil {
		sourceSecret = &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Name: res.Spec.SourceSecretRef.Name, Namespace: jobNS}, sourceSecret); err != nil {
			return ctrlResult, fmt.Errorf("failed to get source secret: %w", err)
		}
	}

	// Reconcile Job
	if apierrors.IsNotFound(jobErr) {
		if res.Spec.TargetCredentialSecretRef != nil {
			if err := verifyAgentCredential(ctx, r.Client, res); err != nil {
				r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "InvalidTargetCredential", "CreateJob", "Refusing to render: %s", err)

				return ctrlResult, err
			}
		}
		err := r.createRenderJob(ctx, res, configSecret, pushSecret, sourceSecret, jobNS)
		if err != nil {
			r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "CreateJobFailed", "CreateJob", "Failed to create job: %s", err)

			return ctrlResult, fmt.Errorf("failed to create job: %w", err)
		}
	}

	// Update Status
	if changed := r.updateResourceStatusFromJob(ctx, res, job); changed {
		if err := r.Status().Update(ctx, res); err != nil {
			return ctrlResult, fmt.Errorf("failed to update status: %w", err)
		}
	}

	ttlDuration := time.Duration(ttlSeconds(res.Spec.FailedJobTTL)) * time.Second

	switch {
	case job.Status.Succeeded > 0:
		cleanupRenderResources(ctx, r, res, job, jobNS)
		log.V(1).Info("Cleaned up after successful job")

		return ctrlResult, nil

	case job.Status.Failed > 0:
		if shouldCleanupSecrets(res, ttlDuration) {
			cleanupSecrets(ctx, r, res, jobNS)
			log.V(1).Info("Cleaned up secrets after failed job TTL")

			return ctrlResult, nil
		}

		remaining := remainingTTL(res, ttlDuration)
		log.V(1).Info("Waiting for TTL to expire before cleaning up secrets", "remainingSeconds", remaining.Seconds())

		return ctrl.Result{RequeueAfter: remaining + time.Second}, nil
	}

	return ctrlResult, nil
}

// taskNamespace returns the namespace to use for Jobs/Secrets.
func (r *RenderTaskReconciler) taskNamespace(res *solarv1alpha1.RenderTask) string {
	return res.Namespace
}

// updateResourceStatusFromJob updates the resource status based on job status
func (r *RenderTaskReconciler) updateResourceStatusFromJob(ctx context.Context, res *solarv1alpha1.RenderTask, job *batchv1.Job) (changed bool) {
	log := ctrl.LoggerFrom(ctx)

	if job == nil {
		changed = apimeta.SetStatusCondition(&res.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeJobScheduled,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: res.Generation,
			Reason:             ReasonDoesNotExist,
			Message:            "Renderer job does not exist",
		})

		return changed
	}

	if job.Status.Succeeded > 0 {
		changed = apimeta.SetStatusCondition(&res.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeJobSucceeded,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: res.Generation,
			Reason:             ReasonJobSucceeded,
			Message:            fmt.Sprintf("Renderer job completed successfully at %v", job.Status.CompletionTime),
		})
		// A pod that failed before a retry succeeded must not leave the RenderTask failed.
		if apimeta.RemoveStatusCondition(&res.Status.Conditions, ConditionTypeJobFailed) {
			changed = true
		}

		chartURL := r.reference(res.Spec.BaseURL, res.Spec.Repository, res.Spec.Tag)
		if res.Status.ChartURL != chartURL {
			res.Status.ChartURL = chartURL
			changed = true
		}

		r.Recorder.Eventf(res, job, corev1.EventTypeNormal, ReasonJobSucceeded, "RunJob", "Renderer job completed successfully")
		log.V(1).Info("Job succeeded", "name", job.Name)

		return changed
	}

	if job.Status.Failed > 0 {
		changed = apimeta.SetStatusCondition(&res.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeJobFailed,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: res.Generation,
			Reason:             ReasonJobFailed,
			Message:            "Renderer job failed",
		})
		r.Recorder.Eventf(res, job, corev1.EventTypeWarning, ReasonJobFailed, "RunJob", "Renderer job failed")
		log.V(1).Info("Job failed", "name", job.Name)

		return changed
	}

	return apimeta.SetStatusCondition(&res.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeJobScheduled,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: res.Generation,
		Reason:             ReasonJobScheduled,
		Message:            fmt.Sprintf("Renderer job is running (active: %d, succeeded: %d, failed: %d)", job.Status.Active, job.Status.Succeeded, job.Status.Failed),
	})
}

// deleteLeftover removes a Job or config Secret that carries this RenderTask's name but
// belongs to an earlier RenderTask of the same name, so its state and config are never
// reused. It requeues until the leftover is gone, garbage collection may still hold it.
// An object at that name not controlled by an earlier RenderTask is left alone.
func (r *RenderTaskReconciler) deleteLeftover(ctx context.Context, res *solarv1alpha1.RenderTask, obj client.Object) (ctrl.Result, error) {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || ref.APIVersion != solarv1alpha1.SchemeGroupVersion.String() || ref.Kind != "RenderTask" || ref.Name != res.Name {
		r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "NameConflict", "Reconcile",
			"%s is not owned by a RenderTask, refusing to replace it", obj.GetName())

		return ctrl.Result{}, fmt.Errorf("%s exists and is not owned by a RenderTask named %s", obj.GetName(), res.Name)
	}

	ctrl.LoggerFrom(ctx).V(1).Info("Deleting leftover of an earlier RenderTask", "name", obj.GetName(), "uid", obj.GetUID())
	// The UID precondition keeps a same-name replacement created since the Get from being deleted.
	// Foreground keeps the Job until its pods are gone, so an old pod cannot push after the new Job.
	uid := obj.GetUID()
	if err := r.Delete(ctx, obj,
		client.PropagationPolicy(metav1.DeletePropagationForeground),
		client.Preconditions{UID: &uid},
	); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("failed to delete leftover %s: %w", obj.GetName(), err)
	}

	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *RenderTaskReconciler) deleteRenderJob(ctx context.Context, res *solarv1alpha1.RenderTask, jobNS string) error {
	job := &batchv1.Job{}
	if err := r.Get(ctx, r.renderJobKey(res, jobNS), job); err != nil {
		return err
	}

	return r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))
}

func (r *RenderTaskReconciler) deleteConfigSecret(ctx context.Context, res *solarv1alpha1.RenderTask, jobNS string) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, r.configSecretKey(res, jobNS), secret); err != nil {
		return err
	}

	return r.Delete(ctx, secret, client.PropagationPolicy(metav1.DeletePropagationBackground))
}

func (r *RenderTaskReconciler) createRenderJob(ctx context.Context, res *solarv1alpha1.RenderTask, configSecret, pushSecret, sourceSecret *corev1.Secret, jobNS string) error {
	jobKey := r.renderJobKey(res, jobNS)
	jobName := jobKey.Name
	backoffLimit := int32(3)
	ttlSecondsAfterFinished := int32(3600)
	if res.Spec.FailedJobTTL != nil {
		ttlSecondsAfterFinished = *res.Spec.FailedJobTTL
	}

	volumes := []corev1.Volume{
		{
			Name: "config",
			Secret: &corev1.SecretVolumeSource{
				SecretName: configSecret.Name,
				Items: []corev1.KeyToPath{
					{
						Key:  "config.json",
						Path: "config.json",
					},
				},
			},
		},
	}
	volumeMounts := []corev1.VolumeMount{
		{
			Name:      "config",
			MountPath: "/etc/renderer/config.json",
			SubPath:   "config.json",
			ReadOnly:  true,
		},
	}
	envVars := []corev1.EnvVar{
		{
			Name: "POD_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				},
			},
		},
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
	}

	if r.RendererCAConfigMap != "" {
		volumes = append(volumes, corev1.Volume{
			Name: "ca-bundle",
			ConfigMap: &corev1.ConfigMapVolumeSource{
				Name: r.RendererCAConfigMap,
				Items: []corev1.KeyToPath{
					{
						Key:  "trust-bundle.pem",
						Path: "ca-bundle.pem",
					},
				},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "ca-bundle",
			MountPath: "/etc/ssl/certs",
			ReadOnly:  true,
		})
		envVars = append(envVars, corev1.EnvVar{
			Name:  "SSL_CERT_FILE",
			Value: "/etc/ssl/certs/ca-bundle.pem",
		})
	}

	pushURL := r.reference(res.Spec.BaseURL, res.Spec.Repository, res.Spec.Tag)

	args := slices.Clone(r.RendererArgs)
	args = append(args, "/etc/renderer/config.json", fmt.Sprintf("--url=%s", pushURL))
	if res.Spec.PlainHTTP {
		args = append(args, "--plain-http=true")
	}

	job := &batchv1.Job{
		Name:      jobName,
		Namespace: jobKey.Namespace,
		Annotations: map[string]string{
			annotationJobName: jobName,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttlSecondsAfterFinished,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:         "renderer",
							Image:        r.RendererImage,
							Command:      []string{r.RendererCommand},
							Args:         args,
							Env:          envVars,
							VolumeMounts: volumeMounts,
						},
					},
					Volumes: volumes,
				},
			},
		},
	}

	if pushSecret != nil {
		switch pushSecret.Type {
		case corev1.SecretTypeBasicAuth:
			job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env,
				corev1.EnvVar{
					Name: "REGISTRY_USERNAME",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							Name: pushSecret.Name,
							Key:  "username",
						},
					},
				},
				corev1.EnvVar{
					Name: "REGISTRY_PASSWORD",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							Name: pushSecret.Name,
							Key:  "password",
						},
					},
				},
			)

		case corev1.SecretTypeDockerConfigJson:
			job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
				Name: "dockerconfig",
				Secret: &corev1.SecretVolumeSource{
					SecretName: pushSecret.Name,
					Items: []corev1.KeyToPath{
						{
							Key:  ".dockerconfigjson",
							Path: "config.json",
						},
					},
				},
			})

			job.Spec.Template.Spec.Containers[0].VolumeMounts = append(job.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      "dockerconfig",
				MountPath: "/etc/renderer/docker/config.json",
				SubPath:   "config.json",
				ReadOnly:  true,
			})

			job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
				Name:  "DOCKER_CONFIG",
				Value: "/etc/renderer/docker",
			})
		default:
		}
	}

	// The Target's agent token, for Releases annotated to receive it. Passed as
	// an env var reference so the token never appears in the RenderTask or its
	// config Secret.
	if ref := res.Spec.TargetCredentialSecretRef; ref != nil {
		job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
			Name: "TARGET_CREDENTIAL_TOKEN",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: *ref,
				Key:                  "token",
			}},
		})
	}

	// The Target's cosign key, mounted as a file. Only the Secret name is
	// referenced here, so the key never appears in the RenderTask or its config
	// Secret. The password is optional because a key may have an empty one.
	if ref := res.Spec.SigningKeySecretRef; ref != nil {
		pod := &job.Spec.Template.Spec
		pod.Volumes = append(pod.Volumes, corev1.Volume{
			Name: "signing-key",
			Secret: &corev1.SecretVolumeSource{
				SecretName: ref.Name,
				Items:      []corev1.KeyToPath{{Key: signingKeyField, Path: signingKeyField}},
			},
		})
		pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "signing-key",
			MountPath: signingKeyMountPath,
			SubPath:   signingKeyField,
			ReadOnly:  true,
		})
		pod.Containers[0].Env = append(pod.Containers[0].Env, corev1.EnvVar{
			Name: "COSIGN_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: *ref,
				Key:                  signingPasswordField,
				Optional:             new(true),
			}},
		})
	}

	// Credentials for reading the OCM component. Kept separate from the push
	// credentials because the source registry is frequently a different one.
	switch {
	case hasBasicAuthKeys(sourceSecret):
		job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env,
			corev1.EnvVar{
				Name: "SOURCE_REGISTRY_USERNAME",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Name: sourceSecret.Name,
						Key:  secretKeyUsername,
					},
				},
			},
			corev1.EnvVar{
				Name: "SOURCE_REGISTRY_PASSWORD",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Name: sourceSecret.Name,
						Key:  secretKeyPassword,
					},
				},
			},
		)

	case hasDockerConfigJSON(sourceSecret):
		// Mounted at its own path so it cannot collide with the push secret's
		// docker config
		job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "source-dockerconfig",
			Secret: &corev1.SecretVolumeSource{
				SecretName: sourceSecret.Name,
				Items: []corev1.KeyToPath{
					{
						Key:  corev1.DockerConfigJsonKey,
						Path: "config.json",
					},
				},
			},
		})

		job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
			job.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      "source-dockerconfig",
				MountPath: sourceDockerConfigPath,
				SubPath:   "config.json",
				ReadOnly:  true,
			})

		job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env,
			corev1.EnvVar{
				Name:  "SOURCE_DOCKER_CONFIG",
				Value: sourceDockerConfigPath,
			})
	}

	if len(r.RendererImagePullSecrets) > 0 {
		refs := make([]corev1.LocalObjectReference, len(r.RendererImagePullSecrets))
		for i, n := range r.RendererImagePullSecrets {
			refs[i] = corev1.LocalObjectReference{Name: n}
		}
		job.Spec.Template.Spec.ImagePullSecrets = refs
	}

	// Set owner references
	if err := controllerutil.SetControllerReference(res, job, r.Scheme); err != nil {
		return fmt.Errorf("failed to set controller reference on Job: %w", err)
	}

	if err := r.Create(ctx, job); err != nil {
		r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "CreationFailed", "Create", "Failed to create job: %s", err)

		return err
	}

	res.Status.JobRef = &corev1.ObjectReference{
		APIVersion: batchv1.SchemeGroupVersion.String(),
		Kind:       "Job",
		Namespace:  job.Namespace,
		Name:       job.Name,
	}

	if err := r.Status().Update(ctx, res); err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}

	return nil
}

// secretKeyUsername and secretKeyPassword are the keys SolAr reads from a
// Registry's solarSecretRef, mirroring pkg/discovery/registry_provider.go.
const (
	secretKeyUsername = "username"
	secretKeyPassword = "password"

	// sourceDockerConfigPath is where a dockerconfigjson source secret is
	// mounted in the render Pod, kept distinct from the push secret's mount.
	sourceDockerConfigPath = "/etc/renderer/source-dockerconfig.json"

	// signingKeyMountPath is where the Target's cosign key is mounted in the
	// render Pod.
	signingKeyMountPath = "/etc/renderer/signing/cosign.key"
)

// hasBasicAuthKeys reports whether secret carries both credential keys with
// non-empty values, regardless of its declared Secret type. Empty values are
// rejected
func hasBasicAuthKeys(secret *corev1.Secret) bool {
	if secret == nil {
		return false
	}

	username, hasUser := secret.Data[secretKeyUsername]
	password, hasPass := secret.Data[secretKeyPassword]

	return hasUser && hasPass && len(username) > 0 && len(password) > 0
}

// hasDockerConfigJSON reports whether secret carries a non-empty docker config,
// the other shape a Registry's solarSecretRef can take.
func hasDockerConfigJSON(secret *corev1.Secret) bool {
	if secret == nil {
		return false
	}

	config, ok := secret.Data[corev1.DockerConfigJsonKey]

	return ok && len(config) > 0
}

func (r *RenderTaskReconciler) createConfigSecret(ctx context.Context, res *solarv1alpha1.RenderTask, jobNS string) (*corev1.Secret, error) {
	// Copy so the injected Signing never leaks back into the RenderTask spec,
	// which the Target controller compares for drift. Signing is only set with
	// the key ref, which only the controller-manager may set.
	cfg := res.Spec.RendererConfig
	cfg.Signing = nil
	if res.Spec.SigningKeySecretRef != nil {
		cfg.Signing = &solarv1alpha1.SigningConfig{KeyPath: signingKeyMountPath, KeyID: res.Spec.Signing.GetKeyID()}
	}

	cfgJson, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}

	secretKey := r.configSecretKey(res, jobNS)
	secret := &corev1.Secret{
		Name:      secretKey.Name,
		Namespace: secretKey.Namespace,
		Annotations: map[string]string{
			annotationSecretName: secretKey.Name,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"config.json": cfgJson,
		},
	}

	// Set owner references
	if err := controllerutil.SetControllerReference(res, secret, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference on Secret: %w", err)
	}

	if err := r.Create(ctx, secret); err != nil {
		r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "CreationFailed", "Create", "Failed to create secret: %s", err)

		return nil, err
	}

	res.Status.ConfigSecretRef = &corev1.ObjectReference{
		APIVersion: corev1.SchemeGroupVersion.String(),
		Kind:       "Secret",
		Namespace:  secret.Namespace,
		Name:       secret.Name,
	}

	if err := r.Status().Update(ctx, res); err != nil {
		return nil, fmt.Errorf("failed to update status: %w", err)
	}

	return secret, nil
}

func (r *RenderTaskReconciler) configSecretKey(res *solarv1alpha1.RenderTask, jobNS string) client.ObjectKey {
	return client.ObjectKey{
		Name:      truncateName(fmt.Sprintf("render-%s", res.Name), maxK8sLabelValueLen),
		Namespace: jobNS,
	}
}

func (r *RenderTaskReconciler) renderJobKey(res *solarv1alpha1.RenderTask, jobNS string) client.ObjectKey {
	return client.ObjectKey{
		Name:      truncateName(fmt.Sprintf("render-%s", res.Name), maxK8sLabelValueLen),
		Namespace: jobNS,
	}
}

func (r *RenderTaskReconciler) reference(baseURL, repo, tag string) string {
	base := baseURL
	if !strings.HasPrefix(base, "oci://") {
		base = fmt.Sprintf("oci://%s", base)
	}

	base = strings.TrimSuffix(base, "/")

	return fmt.Sprintf("%s/%s:%s", base, repo, tag)
}

func ttlSeconds(ttl *int32) int32 {
	if ttl != nil {
		return *ttl
	}

	return 3600
}

func shouldCleanupSecrets(res *solarv1alpha1.RenderTask, ttl time.Duration) bool {
	cond := apimeta.FindStatusCondition(res.Status.Conditions, ConditionTypeJobFailed)

	return cond != nil && time.Since(cond.LastTransitionTime.Time) >= ttl
}

func remainingTTL(res *solarv1alpha1.RenderTask, ttl time.Duration) time.Duration {
	cond := apimeta.FindStatusCondition(res.Status.Conditions, ConditionTypeJobFailed)
	if cond == nil {
		return ttl
	}

	remaining := ttl - time.Since(cond.LastTransitionTime.Time)
	if remaining < 0 {
		return 0
	}

	return remaining
}

func cleanupSecrets(ctx context.Context, r *RenderTaskReconciler, res *solarv1alpha1.RenderTask, jobNS string) {
	if err := r.deleteConfigSecret(ctx, res, jobNS); err != nil && !apierrors.IsNotFound(err) {
		r.Recorder.Eventf(res, nil, corev1.EventTypeWarning, "DeletionFailed", "Delete", "Failed to delete config secret: %s", err)
	}
}

func cleanupRenderResources(ctx context.Context, r *RenderTaskReconciler, res *solarv1alpha1.RenderTask, job *batchv1.Job, jobNS string) {
	cleanupSecrets(ctx, r, res, jobNS)
	if err := r.deleteRenderJob(ctx, res, jobNS); err != nil && !apierrors.IsNotFound(err) {
		r.Recorder.Eventf(res, job, corev1.EventTypeWarning, "DeletionFailed", "Delete", "Failed to delete job: %s", err)
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *RenderTaskReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&solarv1alpha1.RenderTask{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.Secret{}).
		Complete(r)
}
