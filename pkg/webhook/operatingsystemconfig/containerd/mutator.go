// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package containerd

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	extensionswebhook "github.com/gardener/gardener/extensions/pkg/webhook"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/gardener/gardener-extension-image-rewriter/pkg/apis/config/v1alpha1"
	"github.com/gardener/gardener-extension-image-rewriter/pkg/utils/containerd"
)

type mutator struct {
	client client.Client
	config containerd.Configuration
}

func (m *mutator) Mutate(ctx context.Context, new, _ client.Object) error {
	log := logf.FromContext(ctx)

	// Get the shoot provider and region from the ControlPlane, instead of using the significantly bigger Cluster resource.
	// Retrieving and decoding the Cluster resource caused a significant increase in memory usage and CPU load,
	// especially when multiple OperatingSystemConfig resources were being reconciled simultaneously.
	controlPlanes := &extensionsv1alpha1.ControlPlaneList{}
	if err := m.client.List(ctx, controlPlanes, client.InNamespace(new.GetNamespace()), client.Limit(2)); err != nil {
		return fmt.Errorf("failed to list control planes: %w", err)
	}
	if len(controlPlanes.Items) == 0 {
		// Self-hosted shoot clusters with unmanaged infrastructure do not have a ControlPlane resource, so we skip mutation in this case.
		log.Info("No control plane found, skipping mutation", "namespace", new.GetNamespace())
		return nil
	}
	if len(controlPlanes.Items) > 1 {
		return fmt.Errorf("expected exactly one control plane in namespace %q, got %d", new.GetNamespace(), len(controlPlanes.Items))
	}

	osc, ok := new.(*extensionsv1alpha1.OperatingSystemConfig)
	if !ok {
		return fmt.Errorf("expected new object to be of type *extensionsv1alpha1.OperatingSystemConfig, got %T", new)
	}

	if osc.Spec.CRIConfig == nil || osc.Spec.CRIConfig.Name != extensionsv1alpha1.CRINameContainerD {
		return nil
	}

	var (
		shootProvider = controlPlanes.Items[0].Spec.Type
		shootRegion   = controlPlanes.Items[0].Spec.Region
	)

	switch osc.Spec.Purpose {
	case extensionsv1alpha1.OperatingSystemConfigPurposeReconcile:
		for _, upstreamConfig := range m.config.GetUpstreamConfig(shootProvider, shootRegion) {
			if osc.Spec.CRIConfig.Containerd == nil {
				osc.Spec.CRIConfig.Containerd = &extensionsv1alpha1.ContainerdConfig{}
			}

			// Don't overwrite existing upstream configuration to not collide with other extensions (e.g. registry-cache)
			if hasUpstreamConfiguration(osc.Spec.CRIConfig.Containerd, upstreamConfig.Upstream) {
				continue
			}

			log.V(2).Info("Adding registry mirror configuration for node reconciliation", "upstream", upstreamConfig.Upstream)

			osc.Spec.CRIConfig.Containerd.Registries = append(osc.Spec.CRIConfig.Containerd.Registries, extensionsv1alpha1.RegistryConfig{
				Upstream: upstreamConfig.Upstream,
				Server:   ptr.To(upstreamConfig.Server),
				Hosts: []extensionsv1alpha1.RegistryHost{
					{
						URL:          upstreamConfig.HostURL,
						Capabilities: []extensionsv1alpha1.RegistryCapability{extensionsv1alpha1.PullCapability, extensionsv1alpha1.ResolveCapability},
						OverridePath: upstreamConfig.OverridePath,
					},
				},
			})
		}

	case extensionsv1alpha1.OperatingSystemConfigPurposeProvision:
		for _, upstreamConfig := range m.config.GetUpstreamConfig(shootProvider, shootRegion) {
			mirror := containerd.RegistryMirror{
				UpstreamServer: upstreamConfig.Server,
				MirrorHost:     upstreamConfig.HostURL,
				OverridePath:   upstreamConfig.OverridePath,
			}

			log.V(2).Info("Adding registry mirror configuration for node provisioning", "upstream", upstreamConfig.Upstream)

			data, err := mirror.HostsTOML()
			if err != nil {
				return fmt.Errorf("failed to create hosts.toml file for upstream %q: %w", upstreamConfig.Upstream, err)
			}

			osc.Spec.Files = extensionswebhook.EnsureFileWithPath(osc.Spec.Files, extensionsv1alpha1.File{
				Path:        filepath.Join("/etc/containerd/certs.d", upstreamConfig.Upstream, "hosts.toml"),
				Permissions: ptr.To[uint32](0644),
				Content: extensionsv1alpha1.FileContent{
					Inline: &extensionsv1alpha1.FileContentInline{
						Data: data,
					},
				},
			})
		}
	}

	return nil
}

func hasUpstreamConfiguration(containerdConfig *extensionsv1alpha1.ContainerdConfig, upstream string) bool {
	if containerdConfig == nil || containerdConfig.Registries == nil {
		return false
	}

	return slices.ContainsFunc(containerdConfig.Registries, func(registry extensionsv1alpha1.RegistryConfig) bool {
		return registry.Upstream == upstream
	})
}

// NewMutator creates a new Mutator instance.
func NewMutator(client client.Client, config *v1alpha1.Configuration) extensionswebhook.Mutator {
	return &mutator{
		client: client,
		config: containerd.NewConfiguration(config),
	}
}
