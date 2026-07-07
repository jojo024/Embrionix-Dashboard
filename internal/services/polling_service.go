package services

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/embrionix/dashboard/internal/config"
	"github.com/embrionix/dashboard/internal/models"
	"github.com/embrionix/dashboard/internal/repositories"
	"github.com/embrionix/dashboard/pkg/logger"
	"go.uber.org/zap"
)

// PollingService runs background polls against all monitored devices.
type PollingService struct {
	deviceRepo *repositories.DeviceRepository
	pollRepo   *repositories.PollRepository
	pollCfg    config.PollingConfig
	alertCfg   config.AlertingConfig
	notifier   *Notifier

	mu      sync.RWMutex
	results map[string]*pollState // keyed by device ID

	cycle uint64 // incremented each pollAll; drives the full-vs-light decision

	gateMu   sync.Mutex
	lastPoll map[string]time.Time // per-device last poll time; enforces the min interval

	stop chan struct{}
	wg   sync.WaitGroup
}

type pollState struct {
	LastPolledAt   *time.Time
	Reachable      bool
	ReachableRed   *bool
	ReachableBlue  *bool
	ResponseMs     int64
	ResponseMsRed  int64
	ResponseMsBlue int64
	Status         models.DeviceStatus
	Data           *models.DevicePollingData
}

// MinPollIntervalSeconds is the hard floor on how often a device is polled, to
// keep the load on the device's small embedded HTTP server low regardless of
// configuration. The configured interval is clamped up to this if set lower.
const MinPollIntervalSeconds = 5

func NewPollingService(
	deviceRepo *repositories.DeviceRepository,
	pollRepo *repositories.PollRepository,
	cfg config.PollingConfig,
	alertCfg config.AlertingConfig,
) *PollingService {
	if cfg.IntervalSeconds < MinPollIntervalSeconds {
		logger.Warn("polling interval below the minimum; clamping",
			zap.Int("configured", cfg.IntervalSeconds),
			zap.Int("min", MinPollIntervalSeconds))
		cfg.IntervalSeconds = MinPollIntervalSeconds
	}
	return &PollingService{
		deviceRepo: deviceRepo,
		pollRepo:   pollRepo,
		pollCfg:    cfg,
		alertCfg:   alertCfg,
		notifier:   NewNotifier(alertCfg.WebhookURL, alertCfg.WebhookOn),
		results:    make(map[string]*pollState),
		lastPoll:   make(map[string]time.Time),
		stop:       make(chan struct{}),
	}
}

// reservePoll enforces the per-device minimum poll interval across all poll
// paths (scheduled and on-demand). It returns false (with the remaining wait)
// when the device was polled within MinPollIntervalSeconds, otherwise it records
// the attempt and returns true.
func (s *PollingService) reservePoll(deviceID string) (bool, time.Duration) {
	min := time.Duration(MinPollIntervalSeconds) * time.Second
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	if last, ok := s.lastPoll[deviceID]; ok {
		if since := time.Since(last); since < min {
			return false, min - since
		}
	}
	s.lastPoll[deviceID] = time.Now()
	return true, 0
}

// AllowManualPoll is the public guard for on-demand ("Poll Now") requests.
func (s *PollingService) AllowManualPoll(deviceID string) (bool, time.Duration) {
	return s.reservePoll(deviceID)
}

// Notifier returns the alerting webhook notifier so other services (e.g. the
// scheduled report) can reuse the same configured destination.
func (s *PollingService) Notifier() *Notifier { return s.notifier }

func (s *PollingService) Start() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.pollAll() // initial poll on startup
		ticker := time.NewTicker(time.Duration(s.pollCfg.IntervalSeconds) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.pollAll()
			case <-s.stop:
				return
			}
		}
	}()
	logger.Info("polling service started", zap.Int("interval_seconds", s.pollCfg.IntervalSeconds))
}

// StartPruning launches a daily background job that deletes poll history older
// than the configured retention window. A retention of 0 disables pruning.
func (s *PollingService) StartPruning() {
	days := s.pollCfg.HistoryRetentionDays
	if days <= 0 {
		logger.Info("history pruning disabled (retention 0)")
		return
	}
	retention := time.Duration(days) * 24 * time.Hour
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.prune(retention) // prune once on startup
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.prune(retention)
			case <-s.stop:
				return
			}
		}
	}()
	logger.Info("history pruning started", zap.Int("retention_days", days))
}

func (s *PollingService) prune(retention time.Duration) {
	if err := s.pollRepo.PruneOlderThan(retention); err != nil {
		logger.Error("history pruning failed", zap.Error(err))
		return
	}
	if err := s.pollRepo.PruneAlertsOlderThan(retention); err != nil {
		logger.Error("alert pruning failed", zap.Error(err))
		return
	}
	logger.Debug("history pruned", zap.Duration("older_than", retention))
}

func (s *PollingService) Stop() {
	close(s.stop)
	s.wg.Wait()
	logger.Info("polling service stopped")
}

func (s *PollingService) pollAll() {
	devices, err := s.deviceRepo.FindMonitoringEnabled()
	if err != nil {
		logger.Error("failed to load devices for polling", zap.Error(err))
		return
	}

	s.cycle++
	// Full poll on the first cycle, then every full_every cycles.
	fullEvery := s.pollCfg.FullEvery
	if fullEvery < 1 {
		fullEvery = 1
	}
	full := s.cycle == 1 || s.cycle%uint64(fullEvery) == 0

	// Bound concurrency so a large fleet doesn't burst the network at once.
	limit := s.pollCfg.MaxConcurrentPolls
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)

	// Stagger poll starts across (up to half) the cycle so requests are spread out
	// in time rather than fired in one burst — gentler on the switch fabric and the
	// devices. Capped per device so small fleets aren't needlessly delayed.
	stagger := staggerStep(len(devices), s.pollCfg.IntervalSeconds)

	decapPorts := s.loadDecapPorts()

	var wg sync.WaitGroup
	for i, d := range devices {
		d := d
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			s.pollDevice(d, full, decapPorts)
		}()
		if stagger > 0 && i < len(devices)-1 {
			select {
			case <-time.After(stagger):
			case <-s.stop:
				wg.Wait()
				return
			}
		}
	}
	wg.Wait()
}

// staggerStep returns the delay to insert between starting each device's poll so
// that n devices are spread across about half the interval, capped at 250ms each.
func staggerStep(n, intervalSeconds int) time.Duration {
	if n <= 1 {
		return 0
	}
	spread := time.Duration(intervalSeconds) * time.Second / 2
	step := spread / time.Duration(n)
	if step > 250*time.Millisecond {
		step = 250 * time.Millisecond
	}
	return step
}

func (s *PollingService) pollDevice(device models.Device, full bool, decapPorts map[string]bool) {
	if device.ManagementIPRed == "" && device.ManagementIPBlue == "" {
		return
	}
	// Honour the per-device minimum interval (e.g. skip if a manual poll just ran).
	if ok, _ := s.reservePoll(device.ID); !ok {
		return
	}

	timeout := time.Duration(s.pollCfg.TimeoutSeconds) * time.Second
	now := time.Now().UTC()

	state := &pollState{LastPolledAt: &now}
	pollResult := &models.PollResult{
		DeviceID: device.ID,
		PolledAt: now,
	}

	// The EM6 serves its HTTP API on only one management path at a time (the
	// "active" interface, Red or Blue). Poll the API on the active path and
	// only ping the standby.
	activeIface, ip, standbyIface, standbyIP := activeStandby(device)

	// Dual-path reachability: probe Red and Blue independently. The active
	// path gets a TCP connect (it runs the HTTP server); the standby answers
	// ICMP only, so it is pinged.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), timeout)
	defer probeCancel()
	if s.pollCfg.ICMPEnabled {
		s.probeDualPath(probeCtx, device, timeout, state, pollResult, activeIface)
	}

	// If the probe already says the active path is down and there is a standby,
	// try the API there first — the device may have failed over.
	if standbyIP != "" {
		reachable := state.ReachableRed
		if activeIface == models.InterfaceBlue {
			reachable = state.ReachableBlue
		}
		if reachable != nil && !*reachable {
			activeIface, ip, standbyIface, standbyIP = standbyIface, standbyIP, activeIface, ip
		}
	}

	// Carry forward the previous full-poll's static data on a light poll. If we
	// have never had a successful full poll, force a full one this cycle.
	var prevData *models.DevicePollingData
	if prev := s.GetState(device.ID); prev != nil {
		prevData = prev.Data
	}
	if prevData == nil {
		full = true
	}

	attempt := func(tryIP string) (*models.DevicePollingData, int64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		client := NewEmsfpClient(tryIP, "80", s.pollCfg.TimeoutSeconds)
		start := time.Now()
		pd, err := client.Poll(ctx, full, prevData)
		return pd, time.Since(start).Milliseconds(), err
	}

	pollingData, responseMs, err := attempt(ip)
	// The API moved to the other interface? Retry there once and, on success,
	// record it as the new active interface.
	if err != nil && standbyIP != "" {
		if pd, ms, retryErr := attempt(standbyIP); retryErr == nil {
			logger.Info("device API failed over to the other interface",
				zap.String("device", device.Name),
				zap.String("from", activeIface),
				zap.String("to", standbyIface),
			)
			pollingData, responseMs, err = pd, ms, nil
			activeIface, ip = standbyIface, standbyIP
		}
	}
	if err == nil && device.ActiveInterface != activeIface {
		device.ActiveInterface = activeIface // persisted with the Update below
	}

	state.ResponseMs = responseMs
	pollResult.ResponseMs = responseMs

	// Track consecutive slow responses against the configured response-warning
	// threshold (capped at 75% of the poll timeout). A warning is only raised
	// after several consecutive slow polls (see deriveStatus / SlowWarnAfter), so
	// the routine 2-3s latency of these devices never flaps the status.
	slowThreshold := s.alertCfg.ResponseWarnMs
	if slowThreshold <= 0 {
		slowThreshold = 6000
	}
	if timeoutMs := int64(s.pollCfg.TimeoutSeconds) * 1000 * 3 / 4; timeoutMs > 0 && timeoutMs < slowThreshold {
		slowThreshold = timeoutMs
	}

	if err == nil && responseMs > slowThreshold {
		device.SlowResponseCount++
	} else if err == nil {
		// Reset on a fast response
		device.SlowResponseCount = 0
	}
	// On error, keep the slow count (error = effectively slow)

	// Update slow response count in DB
	if err := s.deviceRepo.Update(&device); err != nil {
		logger.Warn("failed to update device slow response count", zap.Error(err))
	}

	if err != nil {
		state.Reachable = false
		state.Status = models.StatusOffline
		pollResult.Reachable = false
		pollResult.ErrorMessage = err.Error()
		logger.Warn("device poll failed",
			zap.String("device", device.Name),
			zap.String("ip", ip),
			zap.Error(err),
		)
	} else {
		state.Reachable = true

		// Strip fibre-only DDM alarms (low TX power/bias) from ports whose SFP is
		// configured as decap/encap — those modules report unreliable optical values.
		if len(decapPorts) > 0 {
			pollingData.Alarms = filterDecapAlarms(pollingData.Alarms, decapPorts)
		}

		state.Data = pollingData

		state.Status = s.deriveStatus(pollingData, device.SlowResponseCount, decapPorts)

		pollResult.Reachable = true
		temp := pollingData.CoreTemp
		fan := pollingData.FanSpeed
		volt := pollingData.CoreVoltage
		pollResult.CoreTemp = &temp
		pollResult.FanSpeed = &fan
		pollResult.CoreVoltage = &volt

		if pollingData.PTP != nil {
			locked := pollingData.PTP.Locked
			offset := pollingData.PTP.OffsetFromMaster
			pollResult.PTPLocked = &locked
			pollResult.PTPOffset = &offset
		}

		if len(pollingData.Ports) > 0 {
			p0tx := pollingData.Ports[0].TxPower
			p0rx := pollingData.Ports[0].RxPower
			p0t := pollingData.Ports[0].Temperature
			pollResult.Port0TxPower = &p0tx
			pollResult.Port0RxPower = &p0rx
			pollResult.Port0Temp = &p0t
		}
		if len(pollingData.Ports) > 1 {
			p1tx := pollingData.Ports[1].TxPower
			p1rx := pollingData.Ports[1].RxPower
			p1t := pollingData.Ports[1].Temperature
			pollResult.Port1TxPower = &p1tx
			pollResult.Port1RxPower = &p1rx
			pollResult.Port1Temp = &p1t
		}
		// Optical data ports 3 & 5 (fibre SFPs) for the power-history chart.
		for _, p := range pollingData.Ports {
			switch p.Port {
			case 3:
				tx, rx := p.TxPower, p.RxPower
				pollResult.Port3TxPower = &tx
				pollResult.Port3RxPower = &rx
			case 5:
				tx, rx := p.TxPower, p.RxPower
				pollResult.Port5TxPower = &tx
				pollResult.Port5RxPower = &rx
			}
		}

		logger.Debug("device polled successfully",
			zap.String("device", device.Name),
			zap.String("ip", ip),
			zap.Int64("response_ms", responseMs),
		)
	}

	s.mu.Lock()
	prev := s.results[device.ID]
	s.results[device.ID] = state
	s.mu.Unlock()

	// Detect a status transition and record/notify. The first poll (no prior
	// state) and the unknown->X warm-up are not treated as alertable events.
	if prev != nil && prev.Status != "" && prev.Status != state.Status {
		s.handleTransition(device, prev.Status, state.Status)
	}

	if err := s.pollRepo.Save(pollResult); err != nil {
		logger.Error("failed to save poll result", zap.Error(err))
	}
}

// handleTransition records a status change as an AlertEvent and fires a webhook
// when the destination status is configured for notification.
func (s *PollingService) handleTransition(device models.Device, from, to models.DeviceStatus) {
	event := models.AlertEvent{
		DeviceID:   device.ID,
		DeviceName: device.Name,
		FromStatus: from,
		ToStatus:   to,
		Message:    transitionMessage(device, to),
		CreatedAt:  time.Now(),
	}

	if err := s.pollRepo.SaveAlert(&event); err != nil {
		logger.Error("failed to save alert event", zap.Error(err))
	}
	logger.Info("device status transition",
		zap.String("device", device.Name),
		zap.String("from", string(from)),
		zap.String("to", string(to)),
	)

	if s.notifier.ShouldNotify(to) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s.notifier.Notify(ctx, event)
		}()
	}
}

// transitionMessage produces a human summary for an alert event, surfacing the
// device's active alarms where relevant.
func transitionMessage(device models.Device, to models.DeviceStatus) string {
	switch to {
	case models.StatusOffline:
		return "Device became unreachable"
	case models.StatusOnline:
		return "Device recovered to healthy"
	default:
		return fmt.Sprintf("Device is now %s", to)
	}
}

// GetState returns the latest poll state for a device.
func (s *PollingService) GetState(deviceID string) *pollState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.results[deviceID]
}

// EnrichDevice attaches live polling data to a device record.
func (s *PollingService) EnrichDevice(device *models.Device) {
	state := s.GetState(device.ID)
	if state == nil {
		device.Status = models.StatusUnknown
		return
	}
	device.Status = state.Status
	device.LastPolledAt = state.LastPolledAt
	device.PollingData = state.Data

	// Prefer independent dual-path results when available; otherwise fall back
	// to the single API-poll reachability for the Red (primary) path.
	if state.ReachableRed != nil {
		device.ReachableRed = state.ReachableRed
	} else {
		b := state.Reachable
		device.ReachableRed = &b
	}
	device.ReachableBlue = state.ReachableBlue
}

// activeStandby resolves which management path the API is polled on (active)
// and which is only pinged (standby). It uses the device's recorded active
// interface, defaulting to Red when not yet detected, and falls back to
// whichever IP is actually configured.
func activeStandby(device models.Device) (activeIface, activeIP, standbyIface, standbyIP string) {
	active := device.ActiveInterface
	if active != models.InterfaceBlue {
		active = models.InterfaceRed
	}
	if active == models.InterfaceRed && device.ManagementIPRed == "" {
		active = models.InterfaceBlue
	} else if active == models.InterfaceBlue && device.ManagementIPBlue == "" {
		active = models.InterfaceRed
	}
	if active == models.InterfaceBlue {
		return models.InterfaceBlue, device.ManagementIPBlue, models.InterfaceRed, device.ManagementIPRed
	}
	return models.InterfaceRed, device.ManagementIPRed, models.InterfaceBlue, device.ManagementIPBlue
}

// probeDualPath checks the Red and Blue management IPs independently and
// records the results on both the live state and the persisted poll result.
// The active interface runs the HTTP management server, so it is probed with a
// TCP connect to port 80; the standby interface answers ICMP only, so it is
// pinged (or TCP-probed when polling.blue_probe is "tcp").
func (s *PollingService) probeDualPath(
	ctx context.Context,
	device models.Device,
	timeout time.Duration,
	state *pollState,
	pollResult *models.PollResult,
	activeIface string,
) {
	probe := func(ip string, active bool) (bool, int64) {
		if active || strings.EqualFold(s.pollCfg.BlueProbe, "tcp") {
			return ProbeTCP(ctx, ip, "80", timeout)
		}
		return ProbeICMP(ctx, ip, timeout)
	}

	var wg sync.WaitGroup
	if device.ManagementIPRed != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, ms := probe(device.ManagementIPRed, activeIface == models.InterfaceRed)
			state.ReachableRed = &ok
			state.ResponseMsRed = ms
			pollResult.ReachableRed = &ok
		}()
	}
	if device.ManagementIPBlue != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, ms := probe(device.ManagementIPBlue, activeIface == models.InterfaceBlue)
			state.ReachableBlue = &ok
			state.ResponseMsBlue = ms
			pollResult.ReachableBlue = &ok
		}()
	}
	wg.Wait()
}

// SlowWarnAfter is how many consecutive slow polls must occur before a "slow
// API" warning is raised (backoff — these devices are routinely a little slow).
const SlowWarnAfter = 3

// microWattToDBm converts a raw SFP optical power reading (µW) to dBm. The
// telemetry/ports power fields are in microwatts (353 µW = -4.52 dBm). Returns
// false for non-positive (no module / no signal) readings.
func microWattToDBm(uw int) (float64, bool) {
	if uw <= 0 {
		return 0, false
	}
	return 10 * math.Log10(float64(uw)/1000.0), true
}

// txPortMonitored reports whether a port is in the TX-power watch list (empty
// list = all ports).
func txPortMonitored(ports []int, port int) bool {
	if len(ports) == 0 {
		return true
	}
	for _, p := range ports {
		if p == port {
			return true
		}
	}
	return false
}

// deriveStatus maps live polling data to a device status using all health
// signals collected from the EM6 (alarms, temperature, PTP lock, link state)
// against the configured alert thresholds. slowCount is the device's current
// run of consecutive slow polls.
func (s *PollingService) deriveStatus(pd *models.DevicePollingData, slowCount int, decapPorts map[string]bool) models.DeviceStatus {
	a := s.alertCfg
	status := models.StatusOnline
	if len(pd.Alarms) > 0 {
		status = models.StatusWarning
	}

	// --- Warning-level checks ---
	if a.TempWarningC > 0 && pd.CoreTemp >= a.TempWarningC && pd.CoreTemp < a.TempCriticalC {
		pd.Alarms = append(pd.Alarms, fmt.Sprintf("Core temperature high (≥%.0f°C)", a.TempWarningC))
		if status == models.StatusOnline {
			status = models.StatusWarning
		}
	}
	// Slow API: only after a sustained run of slow polls (backoff).
	if slowCount >= SlowWarnAfter {
		pd.Alarms = append(pd.Alarms, fmt.Sprintf("Persistently slow API responses (%d consecutive)", slowCount))
		if status == models.StatusOnline {
			status = models.StatusWarning
		}
	}
	// Zero optical power on an active data port (3 or 5) — likely an SFP,
	// configuration, or firmware problem. Raise a warning. Skip for ports
	// configured as decap/encap since their optical readings are unreliable.
	for _, p := range pd.PortDetails {
		if p.PortID != "3" && p.PortID != "5" {
			continue
		}
		if decapPorts[p.PortID] {
			continue
		}
		if p.DDM == nil || !strings.EqualFold(p.Link, "up") {
			continue
		}
		var zero []string
		if p.DDM.TxPower.Current == 0 {
			zero = append(zero, "TX")
		}
		if p.DDM.RxPower.Current == 0 {
			zero = append(zero, "RX")
		}
		if len(zero) > 0 {
			pd.Alarms = append(pd.Alarms, fmt.Sprintf("Port %s: %s power is 0 (link up)", p.PortID, strings.Join(zero, "/")))
			if status == models.StatusOnline {
				status = models.StatusWarning
			}
		}
	}

	// --- Critical conditions escalate above warning ---
	if a.TempCriticalC > 0 && pd.CoreTemp >= a.TempCriticalC {
		pd.Alarms = append(pd.Alarms, fmt.Sprintf("Core temperature critical (≥%.0f°C)", a.TempCriticalC))
		status = models.StatusCritical
	}
	// SFP TX optical power below the configured dBm thresholds. Skip for ports
	// configured as decap/encap since their optical readings are unreliable.
	for _, p := range pd.Ports {
		if !txPortMonitored(a.TxPowerPorts, p.Port) {
			continue
		}
		if decapPorts[strconv.Itoa(p.Port)] {
			continue
		}
		dbm, ok := microWattToDBm(p.TxPower)
		if !ok {
			continue
		}
		if a.TxPowerCritDBm < 0 && dbm < a.TxPowerCritDBm {
			pd.Alarms = append(pd.Alarms, fmt.Sprintf("Port %d: TX power critical (%.1f dBm)", p.Port, dbm))
			status = models.StatusCritical
		} else if a.TxPowerWarnDBm < 0 && dbm < a.TxPowerWarnDBm {
			pd.Alarms = append(pd.Alarms, fmt.Sprintf("Port %d: TX power low (%.1f dBm)", p.Port, dbm))
			if status == models.StatusOnline {
				status = models.StatusWarning
			}
		}
	}

	// PTP not locked = timing loss; critical on a broadcast device.
	if pd.PTP != nil && !pd.PTP.Locked {
		status = models.StatusCritical
	}
	// A populated SFP port that has lost its link is critical.
	for _, p := range pd.PortDetails {
		if p.DDM != nil && strings.EqualFold(p.Link, "down") {
			status = models.StatusCritical
		}
	}
	return status
}

// FleetAlarm is a single active alarm attributed to a device.
type FleetAlarm struct {
	DeviceID   string             `json:"device_id"`
	DeviceName string             `json:"device_name"`
	Status     models.DeviceStatus `json:"status"`
	Message    string             `json:"message"`
	PolledAt   *time.Time         `json:"polled_at"`
}

// FleetAlarms returns every active alarm across all monitored devices, plus an
// "unreachable" entry for devices whose latest poll failed. Device names are
// resolved from the supplied map (id -> name).
func (s *PollingService) FleetAlarms(names map[string]string) []FleetAlarm {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var alarms []FleetAlarm
	for id, state := range s.results {
		name := names[id]
		if !state.Reachable {
			alarms = append(alarms, FleetAlarm{
				DeviceID:   id,
				DeviceName: name,
				Status:     models.StatusOffline,
				Message:    "Device unreachable",
				PolledAt:   state.LastPolledAt,
			})
			continue
		}
		if state.Data == nil {
			continue
		}
		for _, msg := range state.Data.Alarms {
			alarms = append(alarms, FleetAlarm{
				DeviceID:   id,
				DeviceName: name,
				Status:     state.Status,
				Message:    msg,
				PolledAt:   state.LastPolledAt,
			})
		}
	}
	return alarms
}

// loadDecapPorts reads the "sfp.port_types" app setting and returns the set of
// port IDs (e.g. "1", "4") that are configured as decap/encap. Returns nil when
// all ports are fibre (the default / setting absent).
func (s *PollingService) loadDecapPorts() map[string]bool {
	val, err := s.pollRepo.GetSetting("sfp.port_types")
	if err != nil {
		return nil
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(val), &cfg); err != nil {
		logger.Warn("sfp.port_types setting is malformed; treating all ports as fibre", zap.Error(err))
		return nil
	}
	decap := make(map[string]bool, len(cfg))
	for port, sfpType := range cfg {
		if sfpType == "decap" {
			decap[port] = true
		}
	}
	if len(decap) == 0 {
		return nil
	}
	return decap
}

// filterDecapAlarms removes DDM alarms that are expected false positives for
// decap/encap SFP modules (low TX power and low TX bias) so they do not
// surface as fleet alerts.
func filterDecapAlarms(alarms []string, decapPorts map[string]bool) []string {
	out := alarms[:0]
	for _, a := range alarms {
		if !isDecapPortAlarm(a, decapPorts) {
			out = append(out, a)
		}
	}
	return out
}

func isDecapPortAlarm(alarm string, decapPorts map[string]bool) bool {
	for portID := range decapPorts {
		pfx := "Port " + portID + ": "
		if !strings.HasPrefix(alarm, pfx) {
			continue
		}
		rest := alarm[len(pfx):]
		// Suppress only fibre-specific optical alarms; keep link-down etc.
		if strings.HasPrefix(rest, "Low TX power") || strings.HasPrefix(rest, "Low TX bias") {
			return true
		}
	}
	return false
}

// Summary returns aggregate counts across all devices.
func (s *PollingService) Summary() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := map[string]int{
		"online": 0, "offline": 0, "warning": 0, "critical": 0, "unknown": 0,
	}
	for _, state := range s.results {
		switch state.Status {
		case models.StatusOnline:
			counts["online"]++
		case models.StatusOffline:
			counts["offline"]++
		case models.StatusWarning:
			counts["warning"]++
		case models.StatusCritical:
			counts["critical"]++
		default:
			counts["unknown"]++
		}
	}
	return counts
}
