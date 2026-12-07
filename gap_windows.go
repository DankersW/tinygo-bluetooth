package bluetooth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/saltosystems/winrt-go"
	"github.com/saltosystems/winrt-go/windows/devices/bluetooth"
	"github.com/saltosystems/winrt-go/windows/devices/bluetooth/advertisement"
	"github.com/saltosystems/winrt-go/windows/devices/bluetooth/genericattributeprofile"
	"github.com/saltosystems/winrt-go/windows/foundation"
	"github.com/saltosystems/winrt-go/windows/storage/streams"
)

// Address contains a Bluetooth MAC address.
type Address struct {
	MACAddress
}

type Advertisement struct {
	advertisement *advertisement.BluetoothLEAdvertisement
	publisher     *advertisement.BluetoothLEAdvertisementPublisher
}

// DefaultAdvertisement returns the default advertisement instance but does not
// configure it.
func (a *Adapter) DefaultAdvertisement() *Advertisement {
	if a.defaultAdvertisement == nil {
		a.defaultAdvertisement = &Advertisement{}
	}

	return a.defaultAdvertisement
}

// Configure this advertisement.
// on Windows we're only able to set "Manufacturer Data" for advertisements.
// https://learn.microsoft.com/en-us/uwp/api/windows.devices.bluetooth.advertisement.bluetoothleadvertisementpublisher?view=winrt-22621#remarks
// following this c# source for this implementation: https://github.com/microsoft/Windows-universal-samples/blob/main/Samples/BluetoothAdvertisement/cs/Scenario2_Publisher.xaml.cs
// adding service data / localname leads to errors when starting the advertisement.
func (a *Advertisement) Configure(options AdvertisementOptions) error {
	// we can only advertise manufacturer / company data on windows, so no need to continue if we have none
	if len(options.ManufacturerData) == 0 {
		return nil
	}

	if a.publisher != nil {
		a.publisher.Release()
	}

	if a.advertisement != nil {
		a.advertisement.Release()
	}

	pub, err := advertisement.NewBluetoothLEAdvertisementPublisher()
	if err != nil {
		return err
	}

	a.publisher = pub

	ad, err := a.publisher.GetAdvertisement()
	if err != nil {
		return err
	}

	a.advertisement = ad

	vec, err := ad.GetManufacturerData()
	if err != nil {
		return err
	}

	for _, optManData := range options.ManufacturerData {
		writer, err := streams.NewDataWriter()
		if err != nil {
			return err
		}
		defer writer.Release()

		err = writer.WriteBytes(uint32(len(optManData.Data)), optManData.Data)
		if err != nil {
			return err
		}

		buf, err := writer.DetachBuffer()
		if err != nil {
			return err
		}

		manData, err := advertisement.BluetoothLEManufacturerDataCreate(optManData.CompanyID, buf)
		if err != nil {
			return err
		}

		if err = vec.Append(unsafe.Pointer(&manData.IUnknown.RawVTable)); err != nil {
			return err
		}
	}

	return nil
}

// Start advertisement. May only be called after it has been configured.
func (a *Advertisement) Start() error {
	// publisher will be present if we actually have manufacturer data to advertise.
	if a.publisher != nil {
		return a.publisher.Start()
	}

	return nil
}

// Stop advertisement. May only be called after it has been started.
func (a *Advertisement) Stop() error {
	if a.publisher != nil {
		return a.publisher.Stop()
	}

	return nil
}

// Scan starts a BLE scan. It is stopped by a call to StopScan. A common pattern
// is to cancel the scan when a particular device has been found.
func (a *Adapter) Scan(callback func(*Adapter, ScanResult)) error {
	session, err := a.scans.begin()
	if err != nil {
		return err
	}

	// Off this goroutine: a watcher call Windows never returns from must not
	// hold the caller, nor the next scan.
	done := make(chan error, 1)
	go func() { done <- a.runScan(session, callback) }()

	select {
	case err := <-done:
		a.scans.end(session)
		return err
	case <-session.abandoned:
		return session.abandonErr
	}
}

// runScan scans until StopScan stops the watcher or the session is abandoned.
func (a *Adapter) runScan(session *scanSession, callback func(*Adapter, ScanResult)) (err error) {
	done := traceCall("scan: creating the watcher")
	watcher, err := advertisement.NewBluetoothLEAdvertisementWatcher()
	done()
	if err != nil {
		return
	}
	defer watcher.Release()
	session.setStop(func() error {
		defer traceCall("scan: stopping the watcher")()
		return watcher.Stop()
	})

	// Set scanning mode to active so we receive scan responses
	// from devices in advertising mode
	err = watcher.SetScanningMode(advertisement.BluetoothLEScanningModeActive)
	if err != nil {
		return
	}

	// Listen for incoming BLE advertisement packets.
	// We need a TypedEventHandler<TSender, TResult> to listen to events, but since this is a parameterized delegate
	// its GUID depends on the classes used as sender and result, so we need to compute it:
	// TypedEventHandler<BluetoothLEAdvertisementWatcher, BluetoothLEAdvertisementReceivedEventArgs>
	eventReceivedGuid := winrt.ParameterizedInstanceGUID(
		foundation.GUIDTypedEventHandler,
		advertisement.SignatureBluetoothLEAdvertisementWatcher,
		advertisement.SignatureBluetoothLEAdvertisementReceivedEventArgs,
	)
	handler := foundation.NewTypedEventHandler(ole.NewGUID(eventReceivedGuid), func(instance *foundation.TypedEventHandler, sender, arg unsafe.Pointer) {
		if session.isAbandoned() {
			return
		}
		args := (*advertisement.BluetoothLEAdvertisementReceivedEventArgs)(arg)
		result := getScanResultFromArgs(args)
		callback(a, result)
	})
	defer handler.Release()

	token, err := watcher.AddReceived(handler)
	if err != nil {
		return
	}
	defer watcher.RemoveReceived(token)

	// Wait for when advertisement has stopped by a call to StopScan().
	// Advertisement doesn't seem to stop right away, there is an
	// intermediate Stopping state.
	// Buffered: nobody receives once the session is abandoned.
	stoppingChan := make(chan error, 1)
	// TypedEventHandler<BluetoothLEAdvertisementWatcher, BluetoothLEAdvertisementWatcherStoppedEventArgs>
	eventStoppedGuid := winrt.ParameterizedInstanceGUID(
		foundation.GUIDTypedEventHandler,
		advertisement.SignatureBluetoothLEAdvertisementWatcher,
		advertisement.SignatureBluetoothLEAdvertisementWatcherStoppedEventArgs,
	)
	stoppedHandler := foundation.NewTypedEventHandler(ole.NewGUID(eventStoppedGuid), func(_ *foundation.TypedEventHandler, _, arg unsafe.Pointer) {
		args := (*advertisement.BluetoothLEAdvertisementWatcherStoppedEventArgs)(arg)
		errCode, err := args.GetError()
		debugf("scan: watcher stopped, code %d, err %v", errCode, err)
		if err != nil {
			// Got an error while getting the error value, that shouldn't
			// happen.
			stoppingChan <- fmt.Errorf("failed to get stopping error value: %w", err)
		} else if errCode != bluetooth.BluetoothErrorSuccess {
			// Could not stop the scan? I'm not sure when this would actually
			// happen.
			stoppingChan <- fmt.Errorf("failed to stop scanning (error code %d)", errCode)
		}
		close(stoppingChan)
	})
	defer stoppedHandler.Release()

	token, err = watcher.AddStopped(stoppedHandler)
	if err != nil {
		return
	}
	defer watcher.RemoveStopped(token)

	if session.isAbandoned() { // stopped while starting
		debugf("scan: stopped before it started")
		return nil
	}
	done = traceCall("scan: starting the watcher")
	err = watcher.Start()
	done()
	if err != nil {
		return err
	}

	// Wait until advertisement has stopped, and finish.
	select {
	case err := <-stoppingChan:
		return err
	case <-session.abandoned:
		// Nobody waits for this scan any more. Best effort: this may never return.
		debugf("scan: abandoned (%v), stopping its watcher", session.abandonErr)
		_ = watcher.Stop()
		debugf("scan: abandoned watcher stopped")
		return session.abandonErr
	}
}

func getScanResultFromArgs(args *advertisement.BluetoothLEAdvertisementReceivedEventArgs) ScanResult {
	// parse bluetooth address
	addr, _ := args.GetBluetoothAddress()
	adr := Address{}
	for i := range adr.MAC {
		adr.MAC[i] = byte(addr)
		addr >>= 8
	}
	sigStrength, _ := args.GetRawSignalStrengthInDBm()
	result := ScanResult{
		RSSI:    sigStrength,
		Address: adr,
	}

	winAdv, err := args.GetAdvertisement()
	if err != nil {
		return result
	}
	defer winAdv.Release()

	var manufacturerData []ManufacturerDataElement
	mVector, _ := winAdv.GetManufacturerData()
	if mVector != nil {
		defer mVector.Release()
		mSize, _ := mVector.GetSize()
		for i := uint32(0); i < mSize; i++ {
			element, _ := mVector.GetAt(i)
			manData := (*advertisement.BluetoothLEManufacturerData)(element)
			companyID, _ := manData.GetCompanyId()
			buffer, _ := manData.GetData()
			if buffer != nil {
				manufacturerData = append(manufacturerData, ManufacturerDataElement{
					CompanyID: companyID,
					Data:      bufferToSlice(buffer),
				})
				buffer.Release()
			}
			manData.Release()
		}
	}

	// Note: the IsRandom bit is never set.
	localName, _ := winAdv.GetLocalName()
	result.AdvertisementPayload = &advertisementFields{
		AdvertisementFields{
			LocalName:        localName,
			ManufacturerData: manufacturerData,
		},
	}

	return result
}

func bufferToSlice(buffer *streams.IBuffer) []byte {
	dataReader, _ := streams.DataReaderFromBuffer(buffer)
	defer dataReader.Release()
	bufferSize, _ := buffer.GetLength()
	if bufferSize == 0 {
		return nil
	}
	data, _ := dataReader.ReadBytes(bufferSize)
	return data
}

// StopScan stops any in-progress scan. It can be called from within a Scan
// callback to stop the current scan. If no scan is in progress, an error will
// be returned.
//
// A scan Windows does not stop within scanStopTimeout is abandoned, so the
// next Scan can start.
func (a *Adapter) StopScan() error {
	return a.scans.stop(scanStopTimeout)
}

// Device is a connection to a remote peripheral.
type Device struct {
	ctx    context.Context
	cancel context.CancelFunc

	Address Address // the MAC address of the device

	device                        *bluetooth.BluetoothLEDevice
	session                       *genericattributeprofile.GattSession
	connectionStatusListenerToken foundation.EventRegistrationToken
	connectionStatusListener      *foundation.TypedEventHandler
	services                      *openServices
	subscriptions                 *valueSubscriptions
	link                          *linkState
}

// linkState calls the connect handler once for each change of the link.
type linkState struct {
	connected atomic.Bool
	closing   atomic.Bool // set by Disconnect: the device takes no more calls
	handler   func(device Device, connected bool)
}

func (s *linkState) report(d Device, connected bool) {
	if s.connected.CompareAndSwap(!connected, connected) && s.handler != nil {
		s.handler(d, connected)
	}
}

// openServices are the services DiscoverServices returned, which Disconnect closes.
type openServices struct {
	mu   sync.Mutex
	list []*genericattributeprofile.GattDeviceService
}

func (s *openServices) add(srv *genericattributeprofile.GattDeviceService) {
	s.mu.Lock()
	if !slices.Contains(s.list, srv) {
		s.list = append(s.list, srv)
	}
	s.mu.Unlock()
}

func (s *openServices) close() {
	s.mu.Lock()
	list := s.list
	s.list = nil
	s.mu.Unlock()
	debugf("closing %d services", len(list))
	for _, srv := range list {
		_ = srv.Close()
	}
}

// valueSubscription is one characteristic's notification handler.
type valueSubscription struct {
	handler *foundation.TypedEventHandler
	token   foundation.EventRegistrationToken
}

// valueSubscriptions are the notification handlers of a connection. They are
// removed before its services are closed, as Bleak does.
type valueSubscriptions struct {
	mu   sync.Mutex
	list map[*genericattributeprofile.GattCharacteristic]valueSubscription
}

func (s *valueSubscriptions) set(characteristic *genericattributeprofile.GattCharacteristic, subscription valueSubscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.list == nil {
		s.list = make(map[*genericattributeprofile.GattCharacteristic]valueSubscription)
	}
	s.list[characteristic] = subscription
}

// remove unsubscribes one characteristic. Without a subscription it does nothing.
func (s *valueSubscriptions) remove(characteristic *genericattributeprofile.GattCharacteristic) {
	s.mu.Lock()
	subscription, ok := s.list[characteristic]
	delete(s.list, characteristic)
	s.mu.Unlock()
	if ok {
		subscription.cancel(characteristic)
	}
}

func (s *valueSubscriptions) removeAll() {
	s.mu.Lock()
	list := s.list
	s.list = nil
	s.mu.Unlock()
	debugf("removing %d notification handlers", len(list))
	for characteristic, subscription := range list {
		subscription.cancel(characteristic)
	}
}

func (s valueSubscription) cancel(characteristic *genericattributeprofile.GattCharacteristic) {
	if err := characteristic.RemoveValueChanged(s.token); err != nil {
		debugf("removing a notification handler failed: %v", err)
	}
	s.handler.Release()
}

// Connect starts a connection attempt to the given peripheral device address.
//
// On Linux and Windows, the IsRandom part of the address is ignored.
func (a *Adapter) Connect(address Address, params ConnectionParams) (Device, error) {
	var winAddr uint64
	for i := range address.MAC {
		winAddr += uint64(address.MAC[i]) << (8 * i)
	}

	debugf("connect: %s", address.String())

	// IAsyncOperation<BluetoothLEDevice>
	done := traceCall("connect: getting the device")
	bleDeviceOp, err := bluetooth.BluetoothLEDeviceFromBluetoothAddressAsync(winAddr)
	if err != nil {
		done()
		return Device{}, err
	}
	defer bleDeviceOp.Release()

	// We need to pass the signature of the parameter returned by the async operation:
	// IAsyncOperation<BluetoothLEDevice>
	err = awaitAsyncOperation(bleDeviceOp, bluetooth.SignatureBluetoothLEDevice)
	done()
	if err != nil {
		return Device{}, fmt.Errorf("error connecting to device: %w", err)
	}

	res, err := bleDeviceOp.GetResults()
	if err != nil {
		return Device{}, err
	}

	// The returned BluetoothLEDevice is set to null if FromBluetoothAddressAsync can't find the device identified by bluetoothAddress
	if uintptr(res) == 0x0 {
		return Device{}, fmt.Errorf("device with the given address was not found")
	}

	bleDevice := (*bluetooth.BluetoothLEDevice)(res)

	// Creating a BluetoothLEDevice object by calling this method alone doesn't (necessarily) initiate a connection.
	// To initiate a connection, we need to set GattSession.MaintainConnection to true.
	dID, err := bleDevice.GetBluetoothDeviceId()
	if err != nil {
		return Device{}, err
	}
	defer dID.Release()

	// Windows does not support explicitly connecting to a device.
	// Instead it has the concept of a GATT session that is owned
	// by the calling program.
	done = traceCall("connect: getting the GATT session")
	gattSessionOp, err := genericattributeprofile.GattSessionFromDeviceIdAsync(dID) // IAsyncOperation<GattSession>
	if err != nil {
		done()
		return Device{}, err
	}
	defer gattSessionOp.Release()

	err = awaitAsyncOperation(gattSessionOp, genericattributeprofile.SignatureGattSession)
	done()
	if err != nil {
		return Device{}, fmt.Errorf("error getting gatt session: %w", err)
	}

	gattRes, err := gattSessionOp.GetResults()
	if err != nil {
		return Device{}, err
	}
	newSession := (*genericattributeprofile.GattSession)(gattRes)
	// This keeps the device connected until we set maintain_connection = False.
	done = traceCall("connect: maintaining the connection")
	err = newSession.SetMaintainConnection(true)
	done()
	if err != nil {
		return Device{}, err
	}

	ctx, cancel := context.WithCancel(context.Background())

	device := Device{
		ctx:    ctx,
		cancel: cancel,

		Address: address,

		device:        bleDevice,
		session:       newSession,
		services:      &openServices{},
		subscriptions: &valueSubscriptions{},
		link:          &linkState{handler: a.connectHandler},
	}

	// https://learn.microsoft.com/en-us/uwp/api/windows.devices.bluetooth.bluetoothledevice.connectionstatuschanged
	// TypedEventHandler<BluetoothLEDevice,object>
	connectionStatusChangedGUID := winrt.ParameterizedInstanceGUID(
		foundation.GUIDTypedEventHandler,
		bluetooth.SignatureBluetoothLEDevice,
		"cinterface(IInspectable)", // object
	)
	handler := foundation.NewTypedEventHandler(ole.NewGUID(connectionStatusChangedGUID), func(instance *foundation.TypedEventHandler, sender, arg unsafe.Pointer) {
		// No calls into a device that Disconnect is closing: Windows raises this
		// on its own thread, and the close may be waiting for that thread.
		if device.closing() {
			debugf("connection status of %s changed while closing, ignored", address.String())
			return
		}
		status, err := bleDevice.GetConnectionStatus()
		if err != nil {
			debugf("connection status of %s changed, unreadable: %v", address.String(), err)
			return
		}
		connected := status == bluetooth.BluetoothConnectionStatusConnected
		debugf("connection status of %s changed: connected=%t", address.String(), connected)
		device.link.report(device, connected)
	})
	done = traceCall("connect: adding the status listener")
	token, err := device.device.AddConnectionStatusChanged(handler)
	done()
	if err != nil {
		_ = handler.Release()
		_ = device.Disconnect()
		return Device{}, err
	}
	device.connectionStatusListenerToken = token
	device.connectionStatusListener = handler

	// MaintainConnection only starts connecting, so wait like the other backends do.
	// See https://learn.microsoft.com/en-us/uwp/api/windows.devices.bluetooth.genericattributeprofile.gattsession.maintainconnection
	timeout := defaultConnectionTimeout
	if params.ConnectionTimeout != 0 {
		timeout = time.Duration(int64(params.ConnectionTimeout)*625) * time.Microsecond
	}
	done = traceCall("connect: waiting for the link")
	err = waitConnected(device.connected, timeout)
	done()
	if err != nil {
		_ = device.Disconnect()
		return Device{}, err
	}

	// The link can come up before the listener is added, which misses its event.
	device.link.report(device, true)

	return device, nil
}

const (
	defaultConnectionTimeout = 10 * time.Second
	connectionPollInterval   = 50 * time.Millisecond
	disconnectTimeout        = 2 * time.Second
)

var errConnectionTimeout = errors.New("bluetooth: timeout while connecting")

// waitConnected returns once connected reports true, or fails after timeout.
// The fork has no connection status handler, so it polls.
func waitConnected(connected func() (bool, error), timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if ok, err := connected(); err == nil && ok {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errConnectionTimeout
		}
		time.Sleep(connectionPollInterval)
	}
}

// closing reports whether Disconnect has started. From then on no new call
// reaches the device.
func (d Device) closing() bool {
	return d.link != nil && d.link.closing.Load()
}

// LinkUp reports whether Windows has the link to the device up. The GATT
// session maintains the connection, so Windows brings a dropped link back by
// itself. Its services do not come back: see ForgetServices.
func (d Device) LinkUp() bool {
	if d.closing() {
		return false
	}
	up, err := d.connected()
	return err == nil && up
}

// ForgetServices closes the services and notification handlers of a link that
// dropped; they stay dead when Windows brings the link back. DiscoverServices
// has to run again after it.
func (d Device) ForgetServices() {
	if d.closing() {
		return
	}
	defer traceCall("forgetting the services")()
	d.subscriptions.removeAll()
	d.services.close()
}

func (d Device) connected() (bool, error) {
	status, err := d.device.GetConnectionStatus()
	if err != nil {
		return false, err
	}
	return status == bluetooth.BluetoothConnectionStatusConnected, nil
}

// Disconnect from the BLE device. This method is non-blocking and does not
// wait until the connection is fully gone.
func (d Device) Disconnect() error {
	// Once: a second close would release the device, session and listener twice.
	if !d.link.closing.CompareAndSwap(false, true) {
		debugf("disconnect: %s is closed already", d.Address.String())
		return nil
	}
	debugf("disconnect: %s", d.Address.String())
	d.cancel()

	var step atomic.Value // what the close is doing, for the timeout error
	step.Store("starting")
	enter := func(name string) (done func()) {
		step.Store(name)
		return traceCall("disconnect: " + name)
	}

	errCh := make(chan error, 1)
	go func() {
		defer d.device.Release()
		defer d.session.Release()
		if d.connectionStatusListener != nil {
			defer d.connectionStatusListener.Release()
		}

		// The order is Bleak's:
		// https://bleak.readthedocs.io/en/latest/_modules/bleak/backends/winrt/client.html
		done := enter("removing the notification handlers")
		d.subscriptions.removeAll()
		done()

		// HACK: Give Windows BLE stack time to settle before closing.
		// Without this delay, Close() can hang indefinitely on Windows 11.
		time.Sleep(100 * time.Millisecond)

		// Windows keeps open services for seconds and answers AccessDenied to
		// the next discovery of their characteristics.
		done = enter("closing the services")
		d.services.close()
		done()

		done = enter("releasing the connection")
		connErr := d.session.SetMaintainConnection(false)
		done()

		time.Sleep(100 * time.Millisecond)

		done = enter("closing the session")
		sessionCloseErr := d.session.Close()
		done()
		if d.connectionStatusListener != nil {
			done = enter("removing the status listener")
			_ = d.device.RemoveConnectionStatusChanged(d.connectionStatusListenerToken)
			done()
		}
		done = enter("closing the device")
		deviceCloseErr := d.device.Close()
		done()

		errCh <- errors.Join(connErr, sessionCloseErr, deviceCloseErr)
	}()

	var closeErr error
	select {
	case closeErr = <-errCh:
		debugf("disconnect: %s closed, err %v", d.Address.String(), closeErr)
	case <-time.After(disconnectTimeout):
		closeErr = fmt.Errorf("disconnect timed out %s: %w", step.Load(), context.DeadlineExceeded)
		debugStacks(closeErr.Error())
	}
	// A disconnect this side asked for is reported too, once.
	d.link.report(d, false)

	return closeErr
}

// RequestConnectionParams requests a different connection latency and timeout
// of the given device connection. Fields that are unset will be left alone.
// Whether or not the device will actually honor this, depends on the device and
// on the specific parameters.
//
// On Windows, this call doesn't do anything.
func (d Device) RequestConnectionParams(params ConnectionParams) error {
	// TODO: implement this using
	// BluetoothLEDevice.RequestPreferredConnectionParameters.
	return nil
}

// SetRandomAddress sets the random address to be used for advertising.
func (a *Adapter) SetRandomAddress(mac MAC) error {
	return errors.ErrUnsupported
}
