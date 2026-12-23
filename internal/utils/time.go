package utils

import "time"

// JSONTime returns a time that can be written as JSON. Git accepts commits with
// a time zone or a year that JSON times cannot hold, and one such value makes a
// whole report fail. A bad zone becomes UTC and a bad year becomes the zero time.
func JSONTime(value time.Time) time.Time {
	if _, err := value.MarshalJSON(); err == nil {
		return value
	}
	value = value.UTC()
	if _, err := value.MarshalJSON(); err == nil {
		return value
	}
	return time.Time{}
}
