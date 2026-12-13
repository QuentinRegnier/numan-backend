# Benchmark de Reconnaissance & Filiation Visuelle (`tests/vision_benchmark`)

Ce dossier fournit le **harnais reproductible** permettant de mesurer objectivement la qualité du moteur de filiation visuelle (**SHA-256 + PDQ + OpenCV ORB + RANSAC**) sur **tes propres images réelles** (aucune image synthétique générée automatiquement) et de calibrer empiriquement les seuils.

---

## 1. Architecture des dossiers du corpus

Dépose tes images (`.jpg`, `.jpeg`, `.png`, `.webp`, `.avif`) dans les sous-dossiers suivants de `tests/vision_benchmark/corpus/` :

| Dossier | Rôle / Famille de transformation | Exemples de fichiers |
|---|---|---|
| `corpus/00_originals/` | **Images d'origine** (sans aucune transformation) | `img_001.jpg`, `img_002.png` |
| `corpus/01_compression/` | Réencodage JPEG basse qualité, WebP, AVIF | `img_001__jpeg_q15.jpg`, `img_001__avif_q25.avif` |
| `corpus/02_resize/` | Redimensionnement 50 %, 25 %, agrandissement | `img_001__resize_25pct.jpg`, `img_001__upscale_200pct.png` |
| `corpus/03_color_light/` | Luminosité, contraste, saturation, filtres | `img_001__sombre.jpg`, `img_001__filtre_insta.jpg` |
| `corpus/04_crop_rotate_perspective/` | Recadrage, rotation (90°/15°), biais/perspective | `img_001__crop_40pct.jpg`, `img_001__rot_15deg.jpg` |
| `corpus/05_screen_capture_and_photo/` | **Captures d'écran** et **photos d'un écran** prises avec un autre téléphone | `img_001__screenshot_ios.png`, `img_001__photo_ecran.jpg` |
| `corpus/06_blur_noise_glare_moire/` | Flou, bruit ISO, reflets d'écran, moiré | `img_001__flou.jpg`, `img_001__moire_reflet.jpg` |
| `corpus/07_combined/` | Dégradations combinées (ex. photo d'écran + recadrage + flou + compression) | `img_001__photo_ecran_crop_flou.jpg` |
| `corpus/99_hard_negatives/` | **Faux amis (paires négatives)** : photos différentes du même sujet/scène qui **NE doivent PAS** être considérées comme des copies | `neg_001__meme_plage_autre_angle.jpg` |

---

## 2. Comment relier les images entre elles (la « Vérité Terrain » / Correction)

Pour évaluer si le moteur fait bien son travail, le benchmark doit connaître la **correction** (qui est censé matcher avec qui). Deux méthodes sont supportées (et cumulables) :

### Méthode A — Convention de nommage automatique (la plus simple, zéro JSON à éditer)

1. Donne à chaque image d'origine dans `corpus/00_originals/` un identifiant court **sans double underscore (`__`)** :
   - Exemple : `img_001.jpg` -> son identifiant de groupe est **`img_001`**.
2. Pour **chaque variante** de cette image, place-la dans le sous-dossier correspondant en commençant son nom par **`<identifiant>__`** suivi d'une description libre :
   - `corpus/00_originals/img_001.jpg` *(originale)*
   - `corpus/06_blur_noise_glare_moire/img_001__flou.jpg` *(variante floutée)*
   - `corpus/05_screen_capture_and_photo/img_001__photo_ecran.jpg` *(photo prise d'un écran au téléphone)*
   - `corpus/04_crop_rotate_perspective/img_001__crop_visage.jpg` *(recadrage)*

**Comment le benchmark comprend qu'elles sont toutes les trois reliées :**
- Il découpe chaque nom de fichier avant le double underscore `__` :
  - `img_001.jpg` -> groupe `img_001`
  - `img_001__flou.jpg` -> groupe `img_001`
  - `img_001__photo_ecran.jpg` -> groupe `img_001`
- Toutes les images partageant le même `group_id` (`img_001`) forment une **classe d'équivalence (filiation positive)** :
  - Quand le benchmark interroge le moteur avec `img_001.jpg` (ou même avec `img_001__flou.jpg`), **toutes les autres images du groupe `img_001`** DOIVENT être retrouvées (**Vrais Positifs / TP**).
  - Si `img_001__photo_ecran.jpg` n'est pas retrouvée, elle compte comme **Faux Négatif (FN)**.
  - Si une image d'un autre groupe (`img_002...`) ou de `99_hard_negatives/` (`neg_001...`) est remontée comme correspondance, elle compte comme **Faux Positif (FP)**.
- Tout fichier placé dans `corpus/99_hard_negatives/` reçoit automatiquement un groupe négatif unique (`neg:...`) : il ne doit **jamais** matcher une image d'origine ou une variante.

### Méthode B — Fichier explicite `ground_truth.json` (si tu ne veux pas renommer tes fichiers)

Si tu préfères garder des noms de fichiers arbitraires (ex. `IMG_4821.HEIC.jpg`, `Screenshot_2026.png`), copie `ground_truth.example.json` en `ground_truth.json` et liste explicitement les chemins dans `groups` et `hard_negatives`.
Si `ground_truth.json` existe, il est chargé automatiquement (et prioritaire sur la découverte par nom de fichier).

---

## 3. Comment lancer le benchmark

### Prérequis
1. Démarrer le worker C++ isolé (`serverless/vision`) avec un secret HMAC de test :
   ```bash
   docker build -t numan-vision-worker serverless/vision/
   docker run --rm -p 8090:8090 \
     -e VISION_WORKER_SIGNING_KEYS="bench:bench-secret-key-at-least-16b" \
     -e VISION_INDEX_BACKEND="faiss" \
     numan-vision-worker
   ```
   *(Pour comparer **Faiss** vs **Index inversé**, relance le conteneur avec `-e VISION_INDEX_BACKEND="inverted"`.)*

2. Lancer le runner de benchmark depuis la racine du repo (ou `server/`) :
   ```bash
   cd server
   go run ./cmd/vision-benchmark \
     -corpus ../tests/vision_benchmark/corpus \
     -out ../tests/vision_benchmark/results \
     -worker-url http://127.0.0.1:8090 \
     -signing-key bench-secret-key-at-least-16b
   ```

### Mode vérification à blanc (`-dry-run`, sans worker C++)
Avant même de lancer Docker, tu peux vérifier que ton corpus et tes associations de groupes (`img_001`, variantes, `hard_negatives`) sont bien reconnus :
```bash
cd server
go run ./cmd/vision-benchmark \
  -corpus ../tests/vision_benchmark/corpus \
  -out ../tests/vision_benchmark/results \
  -dry-run
```

---

## 4. Comparaison des 4 pipelines & lecture des métriques

Le benchmark évalue automatiquement **4 configurations** sur exactement le même corpus :
1. **`pdq_only`** : empreinte perceptuelle PDQ seule (distance de Hamming `<= VisionPDQProbableThreshold`).
2. **`orb_only`** : descripteurs locaux OpenCV ORB seuls (`matched_points >= VisionORBMinMatchedPointsProbable`).
3. **`pdq_orb`** : union des candidats PDQ + ORB sans vérification géométrique.
4. **`pdq_orb_ransac`** : pipeline complet SHA-256 + PDQ + ORB + homographie géométrique OpenCV **RANSAC** (`homography_valid && inliers >= VisionRANSACMinInliersProbable`).

Les rapports générés dans `tests/vision_benchmark/results/benchmark_report.md` et `benchmark_report.json` affichent :
- **Recall** (`TP / (TP + FN)`) global et **par famille de transformation** (pour voir immédiatement si `05_screen_capture_and_photo` ou `07_combined` décroche).
- **Precision** (`TP / (TP + FP)`) et nombre exact de **Faux Positifs** (notamment sur `99_hard_negatives/`).
- **Latence de recherche** (moyenne et p95 en ms).
- **Coût mémoire / CPU d'indexation** et **taille moyenne d'index par image (Ko)**.

---

## 5. Calibration empirique des seuils

Ajuste les seuils sans recompiler via les variables d'environnement ou `/admin/variables/update` :

| Variable d'environnement | Défaut | Effet |
|---|---|---|
| `VISION_PDQ_STRONG_THRESHOLD` | `31` | Distance Hamming PDQ max pour `strong_match` |
| `VISION_PDQ_PROBABLE_THRESHOLD` | `63` | Distance Hamming PDQ max pour `probable_match` |
| `VISION_ORB_MAX_KEYPOINTS` | `1000` | Plafond de keypoints ORB extraits par image |
| `VISION_ORB_LOWE_RATIO` | `0.75` | Ratio de Lowe (plus bas = moins de FP, plus haut = plus de recall sur photos d'écran) |
| `VISION_ORB_MIN_MATCHED_PROBABLE` | `30` | Points ORB matchés min pour `probable_match` |
| `VISION_RANSAC_MIN_INLIERS_STRONG` | `25` | Inliers RANSAC min pour `strong_match` |
| `VISION_RANSAC_MIN_INLIERS_PROBABLE` | `12` | Inliers RANSAC min pour `probable_match` |
| `VISION_RANSAC_REPROJ_THRESHOLD` | `5.0` | Tolérance de reprojection RANSAC (px) |
| `VISION_RANSAC_MAX_CANDIDATES` | `50` | Nb max de candidats envoyés à RANSAC par requête |
