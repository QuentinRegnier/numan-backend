package main

import (
	json "github.com/goccy/go-json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// CorpusImage représente une image indexable du corpus de benchmark et sa classe de vérité terrain.
type CorpusImage struct {
	ID             int64  `json:"id"`
	GroupID        string `json:"group_id"`         // Même GroupID => filiation positive (ex. "img_001")
	Family         string `json:"family"`           // Nom du sous-dossier (ex. "05_screen_capture_and_photo")
	RelPath        string `json:"rel_path"`         // Chemin relatif au dossier corpus
	AbsPath        string `json:"abs_path"`         // Chemin absolu disque
	IsOriginal     bool   `json:"is_original"`      // true si dans 00_originals
	IsHardNegative bool   `json:"is_hard_negative"` // true si dans 99_hard_negatives
	Label          string `json:"label,omitempty"`
}

// CorpusDataset agrège toutes les images et groupes découverts (par nommage ou ground_truth.json).
type CorpusDataset struct {
	Images    []CorpusImage
	Originals []CorpusImage
	ByGroup   map[string][]CorpusImage
}

type groundTruthFile struct {
	Version string `json:"version"`
	Groups  []struct {
		GroupID  string `json:"group_id"`
		Original string `json:"original"`
		Variants []struct {
			Path   string `json:"path"`
			Family string `json:"family"`
			Label  string `json:"label"`
		} `json:"variants"`
	} `json:"groups"`
	HardNegatives []struct {
		Path        string `json:"path"`
		NearGroupID string `json:"near_group_id"`
		Label       string `json:"label"`
	} `json:"hard_negatives"`
}

var supportedImageExts = map[string]bool{
	".jpg":  true,
	".jpeg": true,
	".png":  true,
	".webp": true,
	".avif": true,
	".bmp":  true,
}

// LoadCorpusDataset charge soit ground_truth.json (s'il existe), soit la convention <source_id>__<variante>.<ext>.
func LoadCorpusDataset(corpusDir, groundTruthPath string) (CorpusDataset, error) {
	if strings.TrimSpace(groundTruthPath) != "" {
		if _, err := os.Stat(groundTruthPath); err == nil {
			return loadFromGroundTruthJSON(filepath.Dir(groundTruthPath), groundTruthPath)
		}
	}
	return discoverFromDirectory(corpusDir)
}

func loadFromGroundTruthJSON(baseDir, jsonPath string) (CorpusDataset, error) {
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		return CorpusDataset{}, numan_error.NewInternal(err)
	}
	var gt groundTruthFile
	if errUn := json.Unmarshal(raw, &gt); errUn != nil {
		return CorpusDataset{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format ground_truth.json invalide.", errUn)
	}

	ds := CorpusDataset{ByGroup: make(map[string][]CorpusImage)}
	var nextID int64 = 1

	for _, g := range gt.Groups {
		gid := strings.TrimSpace(g.GroupID)
		if gid == "" {
			continue
		}
		orig := CorpusImage{
			ID:         nextID,
			GroupID:    gid,
			Family:     "00_originals",
			RelPath:    g.Original,
			AbsPath:    filepath.Join(baseDir, g.Original),
			IsOriginal: true,
		}
		nextID++
		ds.Images = append(ds.Images, orig)
		ds.Originals = append(ds.Originals, orig)
		ds.ByGroup[gid] = append(ds.ByGroup[gid], orig)

		for _, v := range g.Variants {
			fam := strings.TrimSpace(v.Family)
			if fam == "" {
				fam = filepath.Base(filepath.Dir(v.Path))
			}
			img := CorpusImage{
				ID:      nextID,
				GroupID: gid,
				Family:  fam,
				RelPath: v.Path,
				AbsPath: filepath.Join(baseDir, v.Path),
				Label:   v.Label,
			}
			nextID++
			ds.Images = append(ds.Images, img)
			ds.ByGroup[gid] = append(ds.ByGroup[gid], img)
		}
	}

	for _, neg := range gt.HardNegatives {
		img := CorpusImage{
			ID:             nextID,
			GroupID:        "neg:" + neg.Path,
			Family:         "99_hard_negatives",
			RelPath:        neg.Path,
			AbsPath:        filepath.Join(baseDir, neg.Path),
			IsHardNegative: true,
			Label:          neg.Label,
		}
		nextID++
		ds.Images = append(ds.Images, img)
		ds.ByGroup[img.GroupID] = append(ds.ByGroup[img.GroupID], img)
	}

	return ds, nil
}

func discoverFromDirectory(corpusDir string) (CorpusDataset, error) {
	ds := CorpusDataset{ByGroup: make(map[string][]CorpusImage)}
	var paths []string

	err := filepath.WalkDir(corpusDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !supportedImageExts[ext] {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		return CorpusDataset{}, numan_error.NewInternal(err)
	}
	sort.Strings(paths)

	var nextID int64 = 1
	for _, abs := range paths {
		rel, errRel := filepath.Rel(corpusDir, abs)
		if errRel != nil {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		parts := strings.Split(relSlash, "/")
		family := "unknown"
		if len(parts) > 1 {
			family = parts[0]
		}
		base := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))

		isOrig := family == "00_originals"
		isNeg := family == "99_hard_negatives"

		groupID := base
		if isNeg {
			groupID = "neg:" + relSlash
		} else if idx := strings.Index(base, "__"); idx > 0 {
			groupID = base[:idx]
		}

		img := CorpusImage{
			ID:             nextID,
			GroupID:        groupID,
			Family:         family,
			RelPath:        relSlash,
			AbsPath:        abs,
			IsOriginal:     isOrig,
			IsHardNegative: isNeg,
		}
		nextID++
		ds.Images = append(ds.Images, img)
		if isOrig {
			ds.Originals = append(ds.Originals, img)
		}
		ds.ByGroup[groupID] = append(ds.ByGroup[groupID], img)
	}

	return ds, nil
}
