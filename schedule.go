package main

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

const day = 24 * time.Hour

// parseEvery reads a time between checks: 30m, 6h or 2d.
func parseEvery(v string) (time.Duration, error) {
	wrong := errors.New("the time between checks must be whole minutes, hours or days, such as 30m, 6h or 2d, and at most 365 days")
	var d time.Duration
	if n, ok := strings.CutSuffix(v, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days > 365 {
			return 0, wrong
		}
		d = time.Duration(days) * day
	} else {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			return 0, wrong
		}
	}
	if d < time.Minute || d > 365*day || d%time.Minute != 0 {
		return 0, wrong
	}
	return d, nil
}

// splitEvery gives the number and the unit to show: m, h or d.
func splitEvery(d time.Duration) (int, string) {
	switch {
	case d%day == 0:
		return int(d / day), "d"
	case d%time.Hour == 0:
		return int(d / time.Hour), "h"
	}
	return int(d / time.Minute), "m"
}

func everyShort(d time.Duration) string {
	n, unit := splitEvery(d)
	return strconv.Itoa(n) + unit
}

func everyText(d time.Duration) string {
	n, unit := splitEvery(d)
	word := map[string]string{"m": "minute", "h": "hour", "d": "day"}[unit]
	if n == 1 {
		return "every " + word
	}
	return fmt.Sprintf("every %d %ss", n, word)
}

func (s *settings) defaultEvery() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interval
}

// everyOf is the time between checks of one line in the list.
func (s *settings) everyOf(p project) time.Duration {
	if p.every > 0 {
		return p.every
	}
	return s.defaultEvery()
}

func (s *settings) setDefaultEvery(v string) error {
	d, err := parseEvery(v)
	if err != nil {
		return err
	}
	if err := s.saveOwn(func(own *saved) { own.Every = everyShort(d) }); err != nil {
		return err
	}
	s.mu.Lock()
	s.interval = d
	s.mu.Unlock()
	s.wakeUp()
	return nil
}

func (s *settings) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default: // already awake
	}
}

func (s *settings) markRun(key string, at time.Time) {
	s.mu.Lock()
	s.lastRun[key] = at
	s.mu.Unlock()
}

// nextRun is when a line of the list is due. A line that was never checked is due now.
func (s *settings) nextRun(p project) time.Time {
	s.mu.Lock()
	last := s.lastRun[p.key()]
	s.mu.Unlock()
	if last.IsZero() {
		return last
	}
	return last.Add(s.everyOf(p))
}

// due returns the lines that must be checked now, and how long to wait when there are none.
func (s *settings) due(now time.Time) (map[string]bool, time.Duration) {
	wait := time.Minute // never longer, so that a list changed by hand is noticed
	text, err := s.readList()
	if err != nil {
		log.Printf("ERROR cannot read the project list: %v", err)
		return nil, wait
	}
	entries, _ := s.parseList(strings.NewReader(text)) // a full check reports wrong lines
	only := map[string]bool{}
	for _, p := range entries {
		if p.exclude {
			continue
		}
		if left := s.nextRun(p).Sub(now); left <= 0 {
			only[p.key()] = true
		} else {
			wait = min(wait, left)
		}
	}
	return only, wait
}

// checkText tells for the page how often a line is checked, and when next.
func (s *settings) checkText(p project) string {
	text := everyText(s.everyOf(p))
	next := s.nextRun(p)
	if next.Before(time.Now()) {
		return text + ", next soon"
	}
	format := "15:04"
	if time.Until(next) > 20*time.Hour {
		format = "2 Jan 15:04"
	}
	return text + ", next " + next.Local().Format(format)
}
