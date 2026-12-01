package main

import (
	"strings"
	"time"
)

func healthLoop(cfg *RunConfig, stop <-chan struct{}) {
	h := cfg.Health
	if len(h.Test) == 0 || strings.ToUpper(h.Test[0]) == "NONE" {
		return
	}
	interval := durOr(h.Interval, 30)
	timeout := durOr(h.Timeout, 30)
	startPeriod := time.Duration(h.StartPeriod * float64(time.Second))
	startInterval := durOr(h.StartInterval, 5)
	retries := h.Retries
	if retries <= 0 {
		retries = 3
	}
	var argv []string
	switch strings.ToUpper(h.Test[0]) {
	case "CMD":
		argv = h.Test[1:]
	case "CMD-SHELL":
		argv = []string{"/bin/sh", "-c", strings.Join(h.Test[1:], " ")}
	default:
		argv = []string{"/bin/sh", "-c", strings.Join(h.Test, " ")}
	}
	if len(argv) == 0 {
		return
	}
	saveState(func(s *RunState) { s.Health = &HealthState{Status: "starting"} })
	began := time.Now()
	first := true
	for {
		// Probe quickly while still starting so dependants are not held up
		// longer than needed; afterwards use the configured interval.
		wait := interval
		st := currentHealth()
		if st == "starting" {
			wait = startInterval
			if wait > interval {
				wait = interval
			}
			if first {
				wait = time.Second
			}
		}
		first = false
		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
		stateMu.Lock()
		running := state.Status == "running"
		stateMu.Unlock()
		if !running {
			continue
		}
		s := specFromConfig(cfg)
		s.Argv = argv
		hn := cfg.Hostname
		s.Env = envMerge([]string{"HOSTNAME=" + hn}, cfg.Env)
		start := nowRFC()
		code, out, err := runCaptured(s, timeout)
		if err != nil {
			code = -1
			out += "\nHealth check exceeded timeout (" + timeout.String() + ")"
		}
		if len(out) > 4096 {
			out = out[:4096]
		}
		inStart := time.Since(began) < startPeriod
		saveState(func(s *RunState) {
			if s.Health == nil {
				s.Health = &HealthState{Status: "starting"}
			}
			hs := s.Health
			hs.Log = append(hs.Log, HealthLog{Start: start, End: nowRFC(), ExitCode: code, Output: out})
			if len(hs.Log) > 5 {
				hs.Log = hs.Log[len(hs.Log)-5:]
			}
			if code == 0 {
				hs.Status = "healthy"
				hs.FailingStreak = 0
			} else if !inStart || hs.Status != "starting" {
				hs.FailingStreak++
				if hs.FailingStreak >= retries {
					hs.Status = "unhealthy"
				}
			}
		})
	}
}

func currentHealth() string {
	stateMu.Lock()
	defer stateMu.Unlock()
	if state.Health == nil {
		return ""
	}
	return state.Health.Status
}

func durOr(sec float64, def float64) time.Duration {
	if sec <= 0 {
		sec = def
	}
	return time.Duration(sec * float64(time.Second))
}
