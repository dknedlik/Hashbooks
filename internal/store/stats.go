package store

// StoreStats holds store telemetry read from independently sampled lock-free
// atomic counters. Because each counter is loaded independently without holding
// locks, the fields are not an atomic cross-field point-in-time snapshot under
// concurrent mutations.
type StoreStats struct {
	LSN                 uint64 `json:"lsn"`
	WALBytes            int64  `json:"wal_bytes"`
	Works               int64  `json:"works"`
	Editions            int64  `json:"editions"`
	Users               int64  `json:"users"`
	ResidentUsers       int64  `json:"resident_users"`
	DirtyUsers          int64  `json:"dirty_users"`
	ActiveImportUsers   int64  `json:"active_import_users"`
	BackgroundErrors    uint64 `json:"background_errors"`
	Compacting          bool   `json:"compacting"`
	SearchRepacking     bool   `json:"search_repacking"`
	HydrationsTotal     uint64 `json:"hydrations_total"`
	CleanEvictionsTotal uint64 `json:"clean_evictions_total"`
	DirtyEvictionsTotal uint64 `json:"dirty_evictions_total"`
	WALSyncsTotal       uint64 `json:"wal_syncs_total"`
	WALSyncNsTotal      uint64 `json:"wal_sync_ns_total"`
}

// Stats returns store telemetry from independently sampled lock-free atomic
// counters. It acquires zero mutexes and never blocks on WAL, catalog, account,
// or slot locks; callers should not assume cross-field atomic consistency while
// concurrent operations are in flight.
func (s *Store) Stats() StoreStats {
	return StoreStats{
		LSN:                 s.lsn.Load(),
		WALBytes:            s.walBytes.Load(),
		Works:               s.worksCount.Load(),
		Editions:            s.editionsCount.Load(),
		Users:               s.usersCount.Load(),
		ResidentUsers:       s.residentUsersAtomic.Load(),
		DirtyUsers:          s.dirtyUsersAtomic.Load(),
		ActiveImportUsers:   s.activeImportUsersAtomic.Load(),
		BackgroundErrors:    s.bgErrsAtomic.Load(),
		Compacting:          s.compacting.Load(),
		SearchRepacking:     s.repackRunning.Load(),
		HydrationsTotal:     s.hydrationsTotal.Load(),
		CleanEvictionsTotal: s.cleanEvictionsTotal.Load(),
		DirtyEvictionsTotal: s.dirtyEvictionsTotal.Load(),
		WALSyncsTotal:       s.walSyncsTotal.Load(),
		WALSyncNsTotal:      s.walSyncNsTotal.Load(),
	}
}
