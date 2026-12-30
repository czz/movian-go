package ifaddr

import (
	"context"
	"log"
	"net"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/czz/movian-go/internal/asyncio"
	"github.com/czz/movian-go/internal/networking/addrfallback"
	netcore "github.com/czz/movian-go/internal/networking/core"
	"github.com/czz/movian-go/internal/trace"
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
	monitorErrorLogged     bool
	nextCallbackID         int
	asyncioInstance        *asyncio.AsyncIO
	getInterfaces          func(context.Context) ([]*NetInterface, error)
	netInterfaces          func() ([]net.Interface, error)
	goos                   func() string
	routeLocalAddr         func(string) (net.Addr, error)
	traceSystem            *trace.TraceSystem
	monitorPollInterval    time.Duration
}

// NewNetIfAddrManager creates a new network interface manager
func NewNetIfAddrManager(asyncioInstance *asyncio.AsyncIO) *NetIfAddrManager {
	return &NetIfAddrManager{
		networkChangeCallbacks: make(map[int]NetworkChangeCallback),
		asyncioInstance:        asyncioInstance,
	}
}

// GetInterfaces lists all network interfaces and falls back to routed source
// addresses on Android, where net.Interfaces cannot read the netlink dump.
func (nim *NetIfAddrManager) GetInterfaces(ctx context.Context) ([]*NetInterface, error) {
	getInterfaces := nim.netInterfaces
	if getInterfaces == nil {
		getInterfaces = net.Interfaces
	}
	interfaces, err := getInterfaces()
	if addrfallback.NeedsFallback(nim.operatingSystem(), len(interfaces), err) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		localAddr := nim.routeLocalAddr
		if localAddr == nil {
			localAddr = addrfallback.RoutedLocalAddr
		}
		addresses, fallbackErr := addrfallback.SourceAddresses(err, localAddr)
		if fallbackErr != nil {
			nim.logMonitorError(fallbackErr)
			return []*NetInterface{}, nil
		}
		nim.resetMonitorError()
		result := make([]*NetInterface, 0, len(addresses))
		for _, addr := range addresses {
			result = append(result, &NetInterface{
				Name: addr.String(), Addresses: []string{addr.String() + "/32"},
				Flags: "up|running|multicast",
			})
		}
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	nim.resetMonitorError()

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

	if nim.operatingSystem() != "android" {
		interval := nim.monitorPollInterval
		if interval <= 0 {
			interval = 5 * time.Second
		}
		go func() {
			ticker := time.NewTicker(interval)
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

func (nim *NetIfAddrManager) operatingSystem() string {
	if nim.goos != nil {
		return nim.goos()
	}
	return runtime.GOOS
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
	if err != nil {
		nim.logMonitorError(err)
		return
	}
	if ctx.Err() != nil {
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

func (nim *NetIfAddrManager) resetMonitorError() {
	nim.networkChangeMutex.Lock()
	nim.monitorErrorLogged = false
	nim.networkChangeMutex.Unlock()
}

func (nim *NetIfAddrManager) SetTraceSystem(ts *trace.TraceSystem) {
	if nim != nil {
		nim.traceSystem = ts
	}
}

func (nim *NetIfAddrManager) logMonitorError(err error) {
	nim.networkChangeMutex.Lock()
	if nim.monitorErrorLogged {
		nim.networkChangeMutex.Unlock()
		return
	}
	nim.monitorErrorLogged = true
	nim.networkChangeMutex.Unlock()
	if nim.traceSystem != nil {
		nim.traceSystem.Trace(trace.TRACE_ERROR, "NET", "network interface monitor: %v", err)
		return
	}
	log.Printf("network interface monitor: %v", err)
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
