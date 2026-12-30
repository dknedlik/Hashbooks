package catalog

import (
	"context"
	"fmt"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

type PublicWorkInput struct {
	WorkID      uint32
	Title       string
	Authors     []string
	Year        int16
	Description string
	Subjects    []string
}

type Classifier interface {
	Classify(context.Context, PublicWorkInput) (RawClassification, error)
}

type RawClassification struct {
	ReadingProfile       model.ReadingProfile
	Tones, GenreThemes   []string
	Themes               []string
	ContentWarnings      []string
	Model, PromptVersion string
}

// ClassifyWork is an operator hook. Supplying a classifier explicitly enables
// enrichment for this call. Its input is read exclusively from the work catalog.
func (c *Catalog) ClassifyWork(ctx context.Context, workID uint32, taxonomyVersion uint16, cl Classifier) (model.Classification, error) {
	if taxonomyVersion == 0 {
		return model.Classification{}, store.ErrInvalid
	}
	return c.classes.do(ctx, fmt.Sprintf("%d:%d", workID, taxonomyVersion), func(flightCtx context.Context) (model.Classification, error) {
		meta, _ := c.st.GetWorkMeta(workID)
		if meta.Classification.TaxonomyVersion >= taxonomyVersion {
			return meta.Classification, nil
		}
		if cl == nil {
			return model.Classification{}, store.ErrInvalid
		}
		work, ok := c.st.GetWork(workID)
		if !ok {
			return model.Classification{}, store.ErrNotFound
		}
		input := PublicWorkInput{workID, work.Title, work.Authors, work.Year, meta.Description, meta.Subjects}
		raw, err := cl.Classify(flightCtx, input)
		if err != nil {
			return model.Classification{}, err
		}
		result := model.Classification{
			ReadingProfile:  raw.ReadingProfile,
			Themes:          cleanStrings(raw.Themes),
			ContentWarnings: cleanStrings(raw.ContentWarnings),
			Source:          model.ClassificationAIInferred,
			TaxonomyVersion: taxonomyVersion,
			Model:           raw.Model,
			PromptVersion:   raw.PromptVersion,
			ClassifiedAt:    c.opts.Now().Unix(),
		}
		for _, tag := range raw.Tones {
			tone, ok := model.ParseTone(tag)
			if !ok {
				return model.Classification{}, fmt.Errorf("%w: unknown tone %q", store.ErrInvalid, tag)
			}
			result.ToneMask |= tone
		}
		for _, tag := range raw.GenreThemes {
			genre, ok := model.ParseGenreTheme(tag)
			if !ok {
				return model.Classification{}, fmt.Errorf("%w: unknown genre or theme %q", store.ErrInvalid, tag)
			}
			result.GenreThemes |= genre
		}
		if err := result.Validate(); err != nil {
			return model.Classification{}, fmt.Errorf("%w: %w", store.ErrInvalid, err)
		}
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if err := flightCtx.Err(); err != nil {
			return model.Classification{}, err
		}
		if latest, _ := c.st.GetWorkMeta(workID); latest.Classification.TaxonomyVersion >= taxonomyVersion {
			return latest.Classification, nil
		}
		if err := c.st.PutClassification(workID, result); err != nil {
			return model.Classification{}, err
		}
		return result, nil
	})
}
