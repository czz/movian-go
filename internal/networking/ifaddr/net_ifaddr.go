package ifaddr

import (
	"context"
	"net"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/czz/movian-go/internal/asyncio"
	netcore "github.com/czz/movian-go/internal/networking/core"
)

// NetInterface represents a network interface
type NetInterface struct {
	Name      string
	Addresses []string
	Flags     string
}

type interfaceSnapshot struct {
	addresses []string
	up        bool
	running   bool
}

// NetworkChangeCallback is called when network interfaces change
type NetworkChangeCallback func()

// NetIfAddrManager manages network interface monitoring
type NetIfAddrManager struct {
	networkChangeCallbacks map[int]NetworkChangeCallback
	networkChangeMutex     sync.Mutex
	networkMonitorRunning  bool
	networkMonitorCancel   context.CancelFunc
	monitorGeneration      uint64
	monitorRegistered      bool
	monitorCheckMu         sync.Mutex
	monitorInterfaces      map[string]interfaceSnapshot
	nextCallbackID         int
	asyncioInstance        *asyncio.AsyncIO
	getInterfaces          func(context.Context) ([]*NetInterface, error)
}

// NewNetIfAddrManager creates a new network interface manager
func NewNetIfAddrManager(asyncioInstance *asyncio.AsyncIO) *NetIfAddrManager {
	return &NetIfAddrManager{
		networkChangeCallbacks: make(map[int]NetworkChangeCallback),
		asyncioInstance:        asyncioInstance,
	}
}

// GetInterfaces returns all network interfaces
func (nim *NetIfAddrManager) GetInterfaces(ctx context.Context) ([]*NetInterface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	result := make([]*NetInterface, 0, len(interfaces))

	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		ni := &NetInterface{
			Name:      iface.Name,
			Addresses: make([]string, 0, len(addrs)),
			Flags:     iface.Flags.String(),
		}

		for _, addr := range addrs {
			ni.Addresses = append(ni.Addresses, addr.String())
		}

		result = append(result, ni)
	}

	return result, nil
}

// RegisterNetworkChangeCallback registers a callback for network changes
func (nim *NetIfAddrManager) RegisterNetworkChangeCallback(ctx context.Context, cb NetworkChangeCallback) (int, error) {
	if nim == nil {
		return 0, nil
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	default:
	}
	nim.networkChangeMutex.Lock()
	defer nim.networkChangeMutex.Unlock()
	if nim.networkChangeCallbacks == nil {
		nim.networkChangeCallbacks = make(map[int]NetworkChangeCallback)
	}
	nim.nextCallbackID++
	nim.networkChangeCallbacks[nim.nextCallbackID] = cb
	return nim.nextCallbackID, nil
}

// UnregisterNetworkChangeCallback unregisters a network change callback
func (nim *NetIfAddrManager) UnregisterNetworkChangeCallback(ctx context.Context, id int) error {
	if nim == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	nim.networkChangeMutex.Lock()
	defer nim.networkChangeMutex.Unlock()
	delete(nim.networkChangeCallbacks, id)
	return nil
}

// triggerNetworkChange triggers all registered network change callbacks
func (nim *NetIfAddrManager) triggerNetworkChange() {
	nim.networkChangeMutex.Lock()
	callbacks := make([]NetworkChangeCallback, 0, len(nim.networkChangeCallbacks))
	for _, cb := range nim.networkChangeCallbacks {
		callbacks = append(callbacks, cb)
	}
	nim.networkChangeMutex.Unlock()

	for _, cb := range callbacks {
		if cb != nil {
			cb()
		}
	}
}

// StartNetworkMonitor starts monitoring network interface changes
func (nim *NetIfAddrManager) StartNetworkMonitor(ctx context.Context) error {
	if nim == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	nim.networkChangeMutex.Lock()
	if nim.networkMonitorRunning {
		nim.networkChangeMutex.Unlock()
		return nil
	}
	if nim.asyncioInstance == nil {
		nim.asyncioInstance = asyncio.NewAsyncIO()
	}
	monitorCtx, cancel := context.WithCancel(ctx)
	nim.monitorGeneration++
	generation := nim.monitorGeneration
	nim.networkMonitorRunning = true
	nim.networkMonitorCancel = cancel
	nim.networkChangeMutex.Unlock()
	go func() {
		<-monitorCtx.Done()
		nim.networkChangeMutex.Lock()
		if nim.monitorGeneration == generation {
			nim.networkMonitorRunning = false
			nim.networkMonitorCancel = nil
		}
		nim.networkChangeMutex.Unlock()
	}()

	nim.checkInterfaces(monitorCtx, true)
	nim.networkChangeMutex.Lock()
	register := !nim.monitorRegistered
	nim.monitorRegistered = true
	nim.networkChangeMutex.Unlock()
	if register {
		nim.asyncioInstance.RunTask(func(any) {
			nim.asyncioInstance.RegisterForNetworkChanges(func([]netcore.NetIF) {
				nim.asyncioNetworkChange()
			})
		}, nil)
	}

	if runtime.GOOS != "android" {
		go func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-monitorCtx.Done():
					return
				case <-ticker.C:
					nim.checkInterfaces(monitorCtx, false)
				}
			}
		}()
	}
	return nil
}

func (nim *NetIfAddrManager) asyncioNetworkChange() {
	nim.networkChangeMutex.Lock()
	running := nim.networkMonitorRunning
	nim.networkChangeMutex.Unlock()
	if running {
		go nim.checkInterfaces(context.Background(), false)
	}
}

func (nim *NetIfAddrManager) checkInterfaces(ctx context.Context, initial bool) {
	nim.monitorCheckMu.Lock()
	defer nim.monitorCheckMu.Unlock()

	if !initial {
		nim.networkChangeMutex.Lock()
		running := nim.networkMonitorRunning
		nim.networkChangeMutex.Unlock()
		if !running {
			return
		}
	}
	if err := ctx.Err(); err != nil {
		return
	}
	get := nim.getInterfaces
	if get == nil {
		get = nim.GetInterfaces
	}
	interfaces, err := get(ctx)
	if err != nil || ctx.Err() != nil {
		return
	}
	current := make(map[string]interfaceSnapshot, len(interfaces))
	for _, iface := range interfaces {
		flags := "|" + iface.Flags + "|"
		current[iface.Name] = interfaceSnapshot{
			addresses: iface.Addresses,
			up:        strings.Contains(flags, "|up|"),
			running:   strings.Contains(flags, "|running|"),
		}
	}

	changed := initial || !interfacesEqual(nim.monitorInterfaces, current)
	if !changed {
		return
	}
	nim.monitorInterfaces = current
	nim.triggerNetworkChange()
}

// StopNetworkMonitor stops monitoring network interface changes
func (nim *NetIfAddrManager) StopNetworkMonitor(ctx context.Context) error {
	if nim == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	nim.networkChangeMutex.Lock()
	cancel := nim.networkMonitorCancel
	nim.networkMonitorCancel = nil
	nim.networkMonitorRunning = false
	nim.networkChangeMutex.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// interfacesEqual compares two interface maps
func interfacesEqual(a, b map[string]interfaceSnapshot) bool {
	if len(a) != len(b) {
		return false
	}

	for name, iface := range a {
		other, ok := b[name]
		if !ok || iface.up != other.up || iface.running != other.running ||
			!stringSlicesEqual(iface.addresses, other.addresses) {
			return false
		}
	}

	return true
}

// stringSlicesEqual compares two string slices
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
