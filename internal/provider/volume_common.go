package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const gibibyte = 1 << 30

// volumePollInterval is a variable so tests do not wait for real time.
var volumePollInterval = 3 * time.Second

func volumePath(id, action string, account int64, query url.Values) string {
	query.Set("account_id", strconv.FormatInt(account, 10))
	return "/v2/volumes/" + client.Escape(id) + action + "?" + query.Encode()
}

func readVolume(ctx context.Context, c *client.Client, account int64, id string) (client.Volume, error) {
	var volume client.Volume
	err := c.Do(ctx, http.MethodGet, volumePath(id, "", account, url.Values{}), nil, &volume, "")
	return volume, err
}

// accountDevices lists the account's devices, the only public view that has
// both the public ID and the number the volume API needs.
func accountDevices(ctx context.Context, c *client.Client, account int64) (client.DeviceNumbers, error) {
	var devices client.DeviceNumbers
	err := c.Do(ctx, http.MethodGet, "/devices?"+url.Values{"account_id": {strconv.FormatInt(account, 10)}}.Encode(), nil, &devices, "")
	return devices, err
}

func deviceNumber(ctx context.Context, c *client.Client, account int64, publicID string) (int64, error) {
	devices, err := accountDevices(ctx, c, account)
	if err != nil {
		return 0, err
	}
	for _, device := range devices.Devices {
		if device.PublicID == publicID {
			return device.ID, nil
		}
	}
	return 0, fmt.Errorf("device %s is not in this account, or these credentials may not list devices (device:List)", publicID)
}

func devicePublicID(ctx context.Context, c *client.Client, account, number int64) (string, error) {
	devices, err := accountDevices(ctx, c, account)
	if err != nil {
		return "", err
	}
	for _, device := range devices.Devices {
		if device.ID == number {
			return device.PublicID, nil
		}
	}
	return "", fmt.Errorf("device number %d is not in this account's device list, or these credentials may not list devices (device:List)", number)
}

func resolveVMM(ctx context.Context, c *client.Client, id string) (client.VMMRef, error) {
	var vmm client.VMMRef
	if err := c.Do(ctx, http.MethodGet, "/v1/vmms/"+client.Escape(id), nil, &vmm, ""); err != nil {
		return vmm, err
	}
	if vmm.VMMID == "" {
		return vmm, fmt.Errorf("the API returned no volume target for VMM %s", id)
	}
	return vmm, nil
}

// waitVolumeOperation follows an operation the device carries out. An
// operation that needs attention may still recover, so only the timeout ends it.
func waitVolumeOperation(ctx context.Context, c *client.Client, account int64, operation client.VolumeOperation, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	endpoint := "/v2/volume-operations/" + client.Escape(operation.ID) + "?" +
		url.Values{"account_id": {strconv.FormatInt(account, 10)}}.Encode()
	for {
		switch operation.State {
		case "succeeded":
			return nil
		case "failed":
			return fmt.Errorf("%s failed: %s %s", operation.Kind, operation.ErrorCode, operation.ErrorMessage)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not finish within %s (state %q): %s %s", operation.Kind, timeout, operation.State,
				operation.ErrorCode, operation.ErrorMessage)
		case <-time.After(volumePollInterval):
		}
		var current client.VolumeOperation
		if err := c.Do(ctx, http.MethodGet, endpoint, nil, &current, ""); err != nil {
			if ctx.Err() == nil {
				return err
			}
			continue
		}
		operation = current
	}
}
