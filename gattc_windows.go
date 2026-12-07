package bluetooth

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/saltosystems/winrt-go"
	"github.com/saltosystems/winrt-go/windows/devices/bluetooth"
	"github.com/saltosystems/winrt-go/windows/devices/bluetooth/genericattributeprofile"
	"github.com/saltosystems/winrt-go/windows/foundation"
	"github.com/saltosystems/winrt-go/windows/storage/streams"
)

var (
	errNoWrite                   = errors.New("bluetooth: write not supported")
	errNoWriteWithoutResponse    = errors.New("bluetooth: write without response not supported")
	errWriteFailed               = errors.New("bluetooth: write failed")
	errNoRead                    = errors.New("bluetooth: read not supported")
	errReadFailed                = errors.New("bluetooth: read failed")
	errNoNotify                  = errors.New("bluetooth: notify not supported")
	errNoIndicate                = errors.New("bluetooth: indicate not supported")
	errNoNotifyOrIndicate        = errors.New("bluetooth: notify or indicate not supported")
	errInvalidNotificationMode   = errors.New("bluetooth: invalid notification mode")
	errEnableNotificationsFailed = errors.New("bluetooth: enable notifications failed")
	errDeviceClosed              = errors.New("bluetooth: device is disconnected")
)

type NotificationMode = genericattributeprofile.GattCharacteristicProperties

const (
	NotificationModeDisable  NotificationMode = genericattributeprofile.GattCharacteristicPropertiesNone
	NotificationModeNotify   NotificationMode = genericattributeprofile.GattCharacteristicPropertiesNotify
	NotificationModeIndicate NotificationMode = genericattributeprofile.GattCharacteristicPropertiesIndicate
)

// DiscoverServices starts a service discovery procedure. Pass a list of service
// UUIDs you are interested in to this function. Either a slice of all services
// is returned (of the same length as the requested UUIDs and in the same
// order), or if some services could not be discovered an error is returned.
//
// Passing a nil slice of UUIDs will return a complete list of
// services.
func (d Device) DiscoverServices(filterUUIDs []UUID) ([]DeviceService, error) {
	if d.closing() {
		return nil, errDeviceClosed
	}
	defer traceCall("discovering the services")()
	// Not held in use: a release during the discovery leaves these services
	// stamped with a retired generation, and they take no calls.
	generation := d.gatt.generation.Load()

	// IAsyncOperation<GattDeviceServicesResult>
	debugf("discovering the services: starting the operation")
	getServicesOperation, err := d.device.GetGattServicesWithCacheModeAsync(bluetooth.BluetoothCacheModeUncached)
	if err != nil {
		return nil, err
	}
	defer getServicesOperation.Release()

	debugf("discovering the services: waiting for the operation")
	if err := awaitAsyncOperation(getServicesOperation, genericattributeprofile.SignatureGattDeviceServicesResult); err != nil {
		return nil, err
	}

	debugf("discovering the services: reading the result")
	res, err := getServicesOperation.GetResults()
	if err != nil {
		return nil, err
	}

	servicesResult := (*genericattributeprofile.GattDeviceServicesResult)(res)
	defer servicesResult.Release()

	status, err := servicesResult.GetStatus()
	if err != nil {
		return nil, err
	} else if status != genericattributeprofile.GattCommunicationStatusSuccess {
		return nil, fmt.Errorf("could not retrieve device services, operation failed with code %d", status)
	}

	// IVectorView<GattDeviceService>
	servicesVector, err := servicesResult.GetServices()
	if err != nil {
		return nil, err
	}
	defer servicesVector.Release()

	// Convert services vector to array
	servicesSize, err := servicesVector.GetSize()
	if err != nil {
		return nil, err
	}

	debugf("discovering the services: %d found, generation %d", servicesSize, generation)

	var services []DeviceService
	for i := uint32(0); i < servicesSize; i++ {
		s, err := servicesVector.GetAt(i)
		if err != nil {
			return nil, err
		}

		srv := (*genericattributeprofile.GattDeviceService)(s)
		guid, err := srv.GetUuid()
		if err != nil {
			srv.Release()
			return nil, err
		}

		serviceUuid := winRTUuidToUuid(guid)

		// only include services that are included in the input filter
		if len(filterUUIDs) > 0 {
			found := false
			for _, uuid := range filterUUIDs {
				if serviceUuid.String() == uuid.String() {
					// One of the services we're looking for.
					found = true
					break
				}
			}
			if !found {
				srv.Release()
				continue
			}
		}

		d.gatt.addService(func() { _ = srv.Close() }, func() { srv.Release() })

		services = append(services, DeviceService{
			uuidWrapper: serviceUuid,
			service:     srv,
			device:      d,
			generation:  generation,
		})
	}

	return services, nil
}

func winRTUuidToUuid(uuid syscall.GUID) UUID {
	return NewUUID([16]byte{
		byte(uuid.Data1 >> 24),
		byte(uuid.Data1 >> 16),
		byte(uuid.Data1 >> 8),
		byte(uuid.Data1),
		byte(uuid.Data2 >> 8),
		byte(uuid.Data2),
		byte(uuid.Data3 >> 8),
		byte(uuid.Data3),
		uuid.Data4[0], uuid.Data4[1],
		uuid.Data4[2], uuid.Data4[3],
		uuid.Data4[4], uuid.Data4[5],
		uuid.Data4[6], uuid.Data4[7],
	})
}

// uuidWrapper is a type alias for UUID so we ensure no conflicts with
// struct method of the same name.
type uuidWrapper = UUID

// DeviceService is a BLE service on a connected peripheral device.
type DeviceService struct {
	uuidWrapper

	service    *genericattributeprofile.GattDeviceService
	device     Device
	generation uint64 // of device.gatt: a release retires the service
}

// UUID returns the UUID for this DeviceService.
func (s DeviceService) UUID() UUID {
	return s.uuidWrapper
}

// DiscoverCharacteristics discovers characteristics in this service. Pass a
// list of characteristic UUIDs you are interested in to this function. Either a
// list of all requested characteristics is returned, or if some characteristics could not be
// discovered an error is returned. If there is no error, the characteristics
// slice has the same length as the UUID slice with characteristics in the same
// order in the slice as in the requested UUID list.
//
// Passing a nil slice of UUIDs will return a complete
// list of characteristics.
func (s DeviceService) DiscoverCharacteristics(filterUUIDs []UUID) ([]DeviceCharacteristic, error) {
	if s.device.closing() {
		return nil, errDeviceClosed
	}
	defer traceCall("discovering the characteristics of " + s.UUID().String())()

	var characteristics []DeviceCharacteristic
	err := s.device.gatt.use(s.generation, func() (err error) {
		characteristics, err = s.discoverCharacteristics(filterUUIDs)
		return err
	})
	return characteristics, err
}

func (s DeviceService) discoverCharacteristics(filterUUIDs []UUID) ([]DeviceCharacteristic, error) {
	getCharacteristicsOp, err := s.service.GetCharacteristicsWithCacheModeAsync(bluetooth.BluetoothCacheModeUncached)
	if err != nil {
		return nil, err
	}
	defer getCharacteristicsOp.Release()

	// IAsyncOperation<GattCharacteristicsResult>
	if err := awaitAsyncOperation(getCharacteristicsOp, genericattributeprofile.SignatureGattCharacteristicsResult); err != nil {
		return nil, err
	}

	res, err := getCharacteristicsOp.GetResults()
	if err != nil {
		return nil, err
	}

	gattCharResult := (*genericattributeprofile.GattCharacteristicsResult)(res)
	defer gattCharResult.Release()

	status, err := gattCharResult.GetStatus()
	if err != nil {
		return nil, err
	} else if status != genericattributeprofile.GattCommunicationStatusSuccess {
		return nil, fmt.Errorf("could not retrieve service characteristics, operation failed with code %d", status)
	}

	// IVectorView<GattCharacteristic>
	charVector, err := gattCharResult.GetCharacteristics()
	if err != nil {
		return nil, err
	}
	defer charVector.Release()

	// Convert characteristics vector to array
	characteristicsSize, err := charVector.GetSize()
	if err != nil {
		return nil, err
	}

	var characteristics []DeviceCharacteristic
	for i := uint32(0); i < characteristicsSize; i++ {
		c, err := charVector.GetAt(i)
		if err != nil {
			return nil, err
		}

		characteristic := (*genericattributeprofile.GattCharacteristic)(c)
		guid, err := characteristic.GetUuid()
		if err != nil {
			characteristic.Release()
			return nil, err
		}

		characteristicUUID := winRTUuidToUuid(guid)

		properties, err := characteristic.GetCharacteristicProperties()
		if err != nil {
			characteristic.Release()
			return nil, err
		}

		// only include characteristics that are included in the input filter
		if len(filterUUIDs) > 0 {
			found := false
			for _, uuid := range filterUUIDs {
				if characteristicUUID.String() == uuid.String() {
					// One of the characteristics we're looking for.
					found = true
					break
				}
			}
			if !found {
				characteristic.Release()
				continue
			}
		}

		s.device.gatt.addCharacteristic(func() { characteristic.Release() })

		characteristics = append(characteristics, DeviceCharacteristic{
			uuidWrapper:    characteristicUUID,
			service:        s,
			characteristic: characteristic,
			properties:     properties,
		})
	}

	return characteristics, nil
}

// DeviceCharacteristic is a BLE characteristic on a connected peripheral
// device.
type DeviceCharacteristic struct {
	uuidWrapper

	characteristic *genericattributeprofile.GattCharacteristic
	properties     genericattributeprofile.GattCharacteristicProperties

	service DeviceService
}

// UUID returns the UUID for this DeviceCharacteristic.
func (c DeviceCharacteristic) UUID() UUID {
	return c.uuidWrapper
}

func (c DeviceCharacteristic) Properties() uint32 {
	return uint32(c.properties)
}

// GetMTU returns the MTU for the characteristic.
func (c DeviceCharacteristic) GetMTU() (uint16, error) {
	return c.service.device.session.GetMaxPduSize()
}

// Write replaces the characteristic value with a new value. The
// call will return after all data has been written.
func (c DeviceCharacteristic) Write(p []byte) (n int, err error) {
	if c.properties&genericattributeprofile.GattCharacteristicPropertiesWrite == 0 {
		return 0, errNoWrite
	}

	return c.write(p, genericattributeprofile.GattWriteOptionWriteWithResponse)
}

// WriteWithoutResponse replaces the characteristic value with a new value. The
// call will return before all data has been written. A limited number of such
// writes can be in flight at any given time. This call is also known as a
// "write command" (as opposed to a write request).
func (c DeviceCharacteristic) WriteWithoutResponse(p []byte) (n int, err error) {
	if c.properties&genericattributeprofile.GattCharacteristicPropertiesWriteWithoutResponse == 0 {
		return 0, errNoWriteWithoutResponse
	}
	return c.write(p, genericattributeprofile.GattWriteOptionWriteWithoutResponse)
}

func (c DeviceCharacteristic) write(p []byte, mode genericattributeprofile.GattWriteOption) (n int, err error) {
	if c.service.device.closing() {
		return 0, errDeviceClosed
	}
	defer watchCall("writing " + c.UUID().String())()

	err = c.use(func() (err error) {
		n, err = c.writeValue(p, mode)
		return err
	})
	return n, err
}

// use runs a call into the characteristic, unless a release retired it.
func (c DeviceCharacteristic) use(call func() error) error {
	return c.service.device.gatt.use(c.service.generation, call)
}

func (c DeviceCharacteristic) writeValue(p []byte, mode genericattributeprofile.GattWriteOption) (n int, err error) {
	// Convert data to buffer
	writer, err := streams.NewDataWriter()
	if err != nil {
		return 0, err
	}
	defer writer.Release()

	// Add bytes to writer
	if err := writer.WriteBytes(uint32(len(p)), p); err != nil {
		return 0, err
	}

	value, err := writer.DetachBuffer()
	if err != nil {
		return 0, err
	}
	defer value.Release()

	// IAsyncOperation<GattCommunicationStatus>
	asyncOp, err := c.characteristic.WriteValueWithOptionAsync(value, mode)
	if err != nil {
		return 0, err
	}
	defer asyncOp.Release()

	if err := awaitAsyncOperation(asyncOp, genericattributeprofile.SignatureGattCommunicationStatus); err != nil {
		return 0, err
	}

	res, err := asyncOp.GetResults()
	if err != nil {
		return 0, err
	}

	status := genericattributeprofile.GattCommunicationStatus(uintptr(res))

	// Is the status success?
	if status != genericattributeprofile.GattCommunicationStatusSuccess {
		return 0, errWriteFailed
	}

	// Success
	return len(p), nil
}

// Read reads the current characteristic value.
func (c DeviceCharacteristic) Read(data []byte) (int, error) {
	if c.properties&genericattributeprofile.GattCharacteristicPropertiesRead == 0 {
		return 0, errNoRead
	}
	if c.service.device.closing() {
		return 0, errDeviceClosed
	}
	defer watchCall("reading " + c.UUID().String())()

	var n int
	err := c.use(func() (err error) {
		n, err = c.readValue(data)
		return err
	})
	return n, err
}

func (c DeviceCharacteristic) readValue(data []byte) (int, error) {
	readOp, err := c.characteristic.ReadValueWithCacheModeAsync(bluetooth.BluetoothCacheModeUncached)
	if err != nil {
		return 0, err
	}
	defer readOp.Release()

	// IAsyncOperation<GattReadResult>
	if err := awaitAsyncOperation(readOp, genericattributeprofile.SignatureGattReadResult); err != nil {
		return 0, err
	}

	res, err := readOp.GetResults()
	if err != nil {
		return 0, err
	}

	result := (*genericattributeprofile.GattReadResult)(res)
	defer result.Release()

	// A failed read comes back as a non-success status with a nil value, not as an error.
	// https://learn.microsoft.com/en-us/uwp/api/windows.devices.bluetooth.genericattributeprofile.gattreadresult.status
	status, err := result.GetStatus()
	if err != nil {
		return 0, err
	} else if status != genericattributeprofile.GattCommunicationStatusSuccess {
		return 0, fmt.Errorf("%w, operation failed with code %d", errReadFailed, status)
	}

	buffer, err := result.GetValue()
	if err != nil {
		return 0, err
	}
	if buffer == nil {
		return 0, errReadFailed
	}
	defer buffer.Release()

	datareader, err := streams.DataReaderFromBuffer(buffer)
	if err != nil {
		return 0, err
	}
	defer datareader.Release()

	bufferlen, err := buffer.GetLength()
	if err != nil {
		return 0, err
	}

	if bufferlen == 0 {
		return 0, nil
	}

	readBuffer, err := datareader.ReadBytes(bufferlen)
	if err != nil {
		return 0, err
	}

	copy(data, readBuffer)
	return len(readBuffer), nil
}

// EnableNotifications enables notifications or indicate in the Client Characteristic
// Configuration Descriptor (CCCD). And it favors Notify over Indicate.
//
// Users may call EnableNotifications with a nil callback to disable notifications.
func (c DeviceCharacteristic) EnableNotifications(callback func(buf []byte)) error {
	var err error
	if callback == nil {
		err = c.EnableNotificationsWithMode(NotificationModeDisable, nil)
	} else if c.properties&genericattributeprofile.GattCharacteristicPropertiesNotify != 0 {
		err = c.EnableNotificationsWithMode(NotificationModeNotify, callback)
	} else if c.properties&genericattributeprofile.GattCharacteristicPropertiesIndicate != 0 {
		err = c.EnableNotificationsWithMode(NotificationModeIndicate, callback)
	} else {
		return errNoNotifyOrIndicate
	}

	if err != nil {
		return err
	}
	return nil
}

// EnableNotificationsWithMode enables notifications in the Client Characteristic
// Configuration Descriptor (CCCD). This means that most peripherals will send a
// notification with a new value every time the value of the characteristic
// changes. And you can select the disable/notify/indicate mode as you need.
func (c DeviceCharacteristic) EnableNotificationsWithMode(mode NotificationMode, callback func(buf []byte)) error {
	configValue := genericattributeprofile.GattClientCharacteristicConfigurationDescriptorValueNone
	if mode == NotificationModeDisable {
		// set to none mode, which disables notifications.
		configValue = genericattributeprofile.GattClientCharacteristicConfigurationDescriptorValueNone
	} else if mode == NotificationModeIndicate {
		if c.properties&genericattributeprofile.GattCharacteristicPropertiesIndicate == 0 {
			return errNoIndicate
		}
		// set to indicate mode
		configValue = genericattributeprofile.GattClientCharacteristicConfigurationDescriptorValueIndicate
	} else if mode == NotificationModeNotify {
		if c.properties&genericattributeprofile.GattCharacteristicPropertiesNotify == 0 {
			return errNoNotify
		}
		// set to notify mode
		configValue = genericattributeprofile.GattClientCharacteristicConfigurationDescriptorValueNotify
	} else {
		return errInvalidNotificationMode
	}

	if c.service.device.closing() {
		return errDeviceClosed
	}
	defer traceCall("setting notifications of " + c.UUID().String())()

	return c.use(func() error { return c.setNotifications(mode, configValue, callback) })
}

func (c DeviceCharacteristic) setNotifications(mode NotificationMode, configValue genericattributeprofile.GattClientCharacteristicConfigurationDescriptorValue, callback func(buf []byte)) error {
	// Kept on the device, not on c: c is a copy, and a release has to find it.
	gatt := c.service.device.gatt
	gatt.unsubscribe(c.characteristic)

	if mode != NotificationModeDisable {
		// listen value changed event
		// TypedEventHandler<GattCharacteristic,GattValueChangedEventArgs>
		guid := winrt.ParameterizedInstanceGUID(foundation.GUIDTypedEventHandler, genericattributeprofile.SignatureGattCharacteristic, genericattributeprofile.SignatureGattValueChangedEventArgs)
		valueChangedEventHandler := foundation.NewTypedEventHandler(ole.NewGUID(guid), func(instance *foundation.TypedEventHandler, sender, args unsafe.Pointer) {
			valueChangedEvent := (*genericattributeprofile.GattValueChangedEventArgs)(args)

			buf, err := valueChangedEvent.GetCharacteristicValue()
			if err != nil {
				return
			}
			defer buf.Release()

			reader, err := streams.DataReaderFromBuffer(buf)
			if err != nil {
				return
			}
			defer reader.Release()

			buflen, err := buf.GetLength()
			if err != nil {
				return
			}

			data, err := reader.ReadBytes(buflen)
			if err != nil {
				return
			}

			callback(data)
		})
		token, err := c.characteristic.AddValueChanged(valueChangedEventHandler)
		if err != nil {
			valueChangedEventHandler.Release()
			return err
		}
		characteristic := c.characteristic
		gatt.subscribe(characteristic, func() {
			if err := characteristic.RemoveValueChanged(token); err != nil {
				debugf("removing a notification handler failed: %v", err)
			}
			valueChangedEventHandler.Release()
		})
	}

	writeOp, err := c.characteristic.WriteClientCharacteristicConfigurationDescriptorAsync(configValue)
	if err != nil {
		return err
	}
	defer writeOp.Release()

	// IAsyncOperation<GattCommunicationStatus>
	if err := awaitAsyncOperation(writeOp, genericattributeprofile.SignatureGattCommunicationStatus); err != nil {
		return err
	}

	res, err := writeOp.GetResults()
	if err != nil {
		return err
	}

	result := genericattributeprofile.GattCommunicationStatus(uintptr(res))

	if result != genericattributeprofile.GattCommunicationStatusSuccess {
		return errEnableNotificationsFailed
	}

	return nil
}
