// Package disk implements workstation disk space monitoring, two-tier
// hysteresis pressure policy, host-wide GC locking, ambient toolchain cache
// trimming, secondary state hygiene (Git maintenance, archive retention,
// benchmark DB pruning, unified /tmp cleanup), and atomic state persistence.
package disk
