package store

import (
	"fmt"

	"hashbooks/internal/model"
)

type classificationRecord struct {
	WorkID         uint32
	Classification model.Classification
}

func (s *Store) PutWorkMeta(meta model.WorkMeta) error {
	meta.Classification = model.Classification{}
	meta.Subjects = append([]string(nil), meta.Subjects...)
	return s.put(opWorkMeta, &meta)
}

func (s *Store) PutClassification(workID uint32, classification model.Classification) error {
	return s.put(opClassification, &classificationRecord{workID, cloneClassification(classification)})
}

func (s *Store) GetWorkMeta(workID uint32) (model.WorkMeta, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	meta, ok := s.workMeta[workID]
	meta.Subjects = append([]string(nil), meta.Subjects...)
	meta.Classification = cloneClassification(meta.Classification)
	return meta, ok
}

func cloneClassification(c model.Classification) model.Classification {
	c.Themes = append([]string(nil), c.Themes...)
	c.ContentWarnings = append([]string(nil), c.ContentWarnings...)
	return c
}

func (s *Store) putWorkMeta(meta *model.WorkMeta, m mutation) error {
	if !exists(meta.WorkID, len(s.works)) {
		return ErrNotFound
	}
	if !emptyClassification(meta.Classification) {
		return ErrInvalid
	}
	if err := s.commit(opWorkMeta, meta, m); err != nil || m.mode == staging {
		return err
	}
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	next := *meta
	next.Classification = s.workMeta[meta.WorkID].Classification
	s.saveWorkMeta(next)
	s.catalogRev.Add(1)
	s.applied(m)
	return nil
}

func (s *Store) putClassification(record *classificationRecord, m mutation) error {
	id, c := record.WorkID, record.Classification
	if !exists(id, len(s.works)) {
		return ErrNotFound
	}
	if err := c.Validate(); err != nil {
		return invalid(err)
	}
	if m.mode != recovery && m.mode != publishing {
		if s.materializedWorkEncodedSize(id, c.ReadingProfile, c.ToneMask, c.GenreThemes) > maxPayload {
			return fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, maxPayload)
		}
	}
	if err := s.commit(opClassification, record, m); err != nil || m.mode == staging {
		return err
	}
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	meta := s.workMeta[id]
	meta.WorkID, meta.Classification = id, c
	s.saveWorkMeta(meta)
	slot := &s.works[id]
	slot.readingProfile = c.ReadingProfile
	slot.toneMask = c.ToneMask
	slot.genreThemes = c.GenreThemes
	slot.setClassified(true)
	s.catalogRev.Add(1)
	s.applied(m)
	return nil
}

func hasWorkMeta(m model.WorkMeta) bool {
	return m.Subtitle != "" || m.Description != "" || m.SeriesName != "" || m.SeriesPosition != "" || len(m.Subjects) != 0
}

func emptyClassification(c model.Classification) bool {
	if len(c.Themes) != 0 || len(c.ContentWarnings) != 0 {
		return false
	}
	return c.ReadingProfile == 0 && c.ToneMask == 0 && c.GenreThemes == 0 && c.Source == 0 &&
		c.TaxonomyVersion == 0 && c.Model == "" && c.PromptVersion == "" && c.ClassifiedAt == 0
}

func (s *Store) saveWorkMeta(m model.WorkMeta) {
	if !hasWorkMeta(m) && emptyClassification(m.Classification) {
		delete(s.workMeta, m.WorkID)
		return
	}
	if s.workMeta == nil {
		s.workMeta = make(map[uint32]model.WorkMeta)
	}
	s.workMeta[m.WorkID] = m
}
