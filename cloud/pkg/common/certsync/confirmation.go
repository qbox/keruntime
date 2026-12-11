package certsync

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func numericResourceVersion(version string) uint64 {
	rv, err := strconv.ParseUint(version, 10, 64)
	if err != nil {
		return 0
	}
	return rv
}

func (c *Controller) confirmSecret(ctx context.Context, client corev1client.SecretInterface, input *sourceInput) error {
	if c.historyOnly && !input.cached.exists {
		// A point List returns the resource version of a confirmed absence,
		// unlike a GET that returns NotFound. The selector limits it to
		// this historical source even if it has been recreated.
		list, err := client.List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", input.key.name).String()})
		if err != nil {
			return fmt.Errorf("confirm journal source Secret %s/%s: %w", input.key.namespace, input.key.name, err)
		}
		for i := range list.Items {
			if secret := &list.Items[i]; secret.Name == input.key.name {
				return input.confirm(secret, true)
			}
		}
		input.absentThrough = numericResourceVersion(list.ResourceVersion)
		return nil
	}
	secret, err := client.Get(ctx, input.key.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		secret = nil
	} else if err != nil {
		return fmt.Errorf("confirm certificate source Secret %s/%s: %w", input.key.namespace, input.key.name, err)
	}
	return input.confirm(secret, c.historyOnly)
}

func (c *Controller) confirmNamespace(ctx context.Context, namespace string, inputs []*sourceInput, list bool) error {
	core := c.client.CoreV1()
	client := core.Secrets(namespace)
	if !list {
		for _, input := range inputs {
			if err := c.confirmSecret(ctx, client, input); err != nil {
				return err
			}
		}
		return nil
	}
	wanted := make(map[string]*sourceInput, len(inputs))
	for _, input := range inputs {
		wanted[input.key.name] = input
	}
	// Fetch full objects only for native Secrets. A native Secret lacking
	// appName or domain is confirmed as unmanaged, not incorrectly absent.
	opts := metav1.ListOptions{LabelSelector: nativeSecrets, Limit: secretPageSize}
	var version string
	for len(wanted) != 0 {
		page, err := client.List(ctx, opts)
		if err != nil {
			return fmt.Errorf("confirm native certificate sources in namespace %s: %w", namespace, err)
		}
		if opts.Continue == "" {
			version = page.ResourceVersion
		} else if page.ResourceVersion != version || page.Continue == opts.Continue {
			return fmt.Errorf("confirm native certificate sources in namespace %s: inconsistent List pagination", namespace)
		}
		for i := range page.Items {
			secret := &page.Items[i]
			if input := wanted[secret.Name]; input != nil {
				// confirm retains only encoded live data, not the List's backing array.
				if err := input.confirm(secret, c.historyOnly); err != nil {
					return err
				}
				delete(wanted, secret.Name)
			}
		}
		if page.Continue == "" {
			break
		}
		opts.Continue = page.Continue
	}
	if len(wanted) < bulkConfirmation {
		// A few targeted reads are cheaper than listing unrelated metadata.
		for _, input := range wanted {
			if err := c.confirmSecret(ctx, client, input); err != nil {
				return err
			}
		}
		return nil
	}
	if err := confirmNonNativeMetadata(ctx, core.RESTClient(), namespace, version, wanted); err != nil {
		return err
	}
	if c.historyOnly {
		// Both paginated lists used the same revision. Only names absent
		// from both lists remain in wanted.
		for _, input := range wanted {
			input.absentThrough = numericResourceVersion(version)
		}
	}
	return nil
}

func confirmNonNativeMetadata(ctx context.Context, client rest.Interface, namespace, version string, wanted map[string]*sourceInput) error {
	// Match the native List's revision: otherwise a Secret relabeled from
	// non-native to native between the two lists could be missed by both.
	if version == "" || version == "0" {
		return fmt.Errorf("confirm non-native Secret metadata in namespace %s: native List has no usable resource version", namespace)
	}
	if nativeClient, ok := client.(*rest.RESTClient); client == nil || (ok && nativeClient == nil) {
		return fmt.Errorf("confirm non-native Secret metadata in namespace %s: no REST client", namespace)
	}
	// Request only metadata, without a full-object fallback. A filter keeps
	// native Secrets already found by the first pass out of these pages.
	opts := metav1.ListOptions{
		LabelSelector: nonNativeSecrets, Limit: secretPageSize,
		ResourceVersion: version, ResourceVersionMatch: metav1.ResourceVersionMatchExact,
	}
	for {
		data, err := client.Get().Namespace(namespace).Resource("secrets").
			VersionedParams(&opts, scheme.ParameterCodec).
			SetHeader("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1").
			Do(ctx).Raw()
		if err != nil {
			return fmt.Errorf("confirm non-native Secret metadata in namespace %s: %w", namespace, err)
		}
		var page metav1.PartialObjectMetadataList
		if err := json.Unmarshal(data, &page); err != nil {
			return fmt.Errorf("decode non-native Secret metadata in namespace %s: %w", namespace, err)
		}
		if page.APIVersion != "meta.k8s.io/v1" || page.Kind != "PartialObjectMetadataList" || page.ResourceVersion != version {
			return fmt.Errorf("confirm non-native Secret metadata in namespace %s: unexpected metadata List kind, version, or resource version", namespace)
		}
		for i := range page.Items {
			secret := &page.Items[i]
			if input := wanted[secret.Name]; input != nil {
				if secret.Labels[constants.ConfigType] == constants.Native {
					return fmt.Errorf("confirm non-native Secret metadata in namespace %s: native Secret %s matched non-native selector", namespace, secret.Name)
				}
				input.state = sourceState{exists: true, uid: secret.UID, version: secret.ResourceVersion}
				delete(wanted, secret.Name)
			}
		}
		if page.Continue == "" || len(wanted) == 0 {
			return nil
		}
		if page.Continue == opts.Continue {
			return fmt.Errorf("confirm non-native Secret metadata in namespace %s: repeated List continuation", namespace)
		}
		// The token retains the exact view across pages, and Kubernetes
		// forbids combining ResourceVersionMatch with a continue token.
		opts.Continue = page.Continue
		opts.ResourceVersion, opts.ResourceVersionMatch = "", ""
	}
}
