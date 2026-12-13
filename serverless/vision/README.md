# `serverless/vision` — Worker C++ Isolé de Reconnaissance & Filiation Visuelle

Worker C++20 isolé suivant strictement le modèle de sécurité de `serverless/watermark/`.

## Isolation & Sécurité
- **Zéro accès** à PostgreSQL, MongoDB, Redis, JWT ou Legal Vault.
- Accès **lecture seule** à `minio-hot` (`s3:GetObject`) pour télécharger les blobs actifs (`blobs/v1/<aa>/<bb>/<sha256>.avif`), et backup optionnel des descripteurs `.orb` sur S3.
- Volume **NVMe local** (`/var/lib/numan-vision`) hébergeant les descripteurs binaires `.orb` et l'index Hamming actif (**Faiss `IndexBinaryFlat`/`IndexBinaryIVF`** ou **index inversé multi-probe**, sélectionnable via `VISION_INDEX_BACKEND=faiss|inverted` pour benchmark).
- Authentification HMAC-SHA256 dédiée :
  - **Entrant (`server/` -> `serverless/vision/`)** : `VISION_WORKER_SIGNING_KEYS` (`X-Vision-Timestamp`, `X-Vision-Signature`).
  - **Sortant (`serverless/vision/` -> `server:8081/internal/vision/v1/ingest-result`)** : `VISION_WORKER_INGEST_KEYS` (`X-Numan-Protocol-Version: v1`, `X-Numan-Key-Id`, `X-Numan-Timestamp`, `X-Numan-Nonce`, `X-Numan-Body-SHA256`, `X-Numan-Signature`).

## Endpoints internes (ClusterIP uniquement, aucun Ingress public)
- `GET /healthz`, `GET /readyz`, `GET /metrics`
- `POST /internal/vision/v1/extract/pdq` : empreinte perceptuelle Meta PDQ 256 bits + qualité.
- `POST /internal/vision/v1/extract/orb` : extraction OpenCV ORB (plafond configurable `VISION_ORB_MAX_KEYPOINTS=1000`), persistance NVMe (`.orb`), ingestion dans l'index Hamming actif et backup S3 optionnel.
- `POST /internal/vision/v1/index/rebuild` : compaction / reconstruction complète de l'index NVMe depuis les archives `.orb` S3 ou ré-extraction depuis les originaux S3.
- `POST /internal/vision/v1/search/candidates` : recherche rapide des top candidats ORB dans l'index binaire NVMe.
- `POST /internal/vision/v1/verify/ransac` : matching géométrique OpenCV (`BFMatcher(NORM_HAMMING)` + ratio Lowe + `findHomography(RANSAC)`).
