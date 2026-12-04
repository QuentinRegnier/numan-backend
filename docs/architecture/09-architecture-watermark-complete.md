# Architecture Complète du Système Watermark (Autorisation `media_service`, Serverless AVIF/DCT/BCH5, HiLo PostgreSQL & Forensique)

> **Spécification Technique d'Architecture — Source de Vérité Codebase (`numan-backend`)**
> Document de référence exhaustif couvrant le chemin de données intégral de bout en bout : de l'upload/activation d'un média dans [`media_service`](https://github.com/QuentinRegnier/nubo-backend/tree/main/server/internal/service/media_service) jusqu'à la délivrance de l'image tatouée par [`serverless/watermark`](https://github.com/QuentinRegnier/nubo-backend/tree/main/serverless/watermark), incluant la cascade L1/L2/L3, les tables et fonctions SQL, la cryptographie asymétrique Ed25519, les mathématiques complètes du code $\text{BCH}(127, 92, t=5)$ et de la stéganographie DCT Koch-Zhao, l'ingestion locale datacenter (`:8081`) et l'extraction forensique.

---

## Table des Matières

- **PARTIE I — GENÈSE, RÉFLEXION ET ARBITRAGES ARCHITECTURAUX**
  - [1. Problématique & Enjeux : Traçabilité Forensique Zero-Trust à Faible Latence](#1-problématique--enjeux--traçabilité-forensique-zero-trust-à-faible-latence)
  - [2. Pourquoi le Watermark v2 (`Ed25519 + HiLo 61-bit + BCH5 + DCT`) ?](#2-pourquoi-le-watermark-v2-ed25519--hilo-61-bit--bch5--dct-)
  - [3. Séparation Cryptographique des Frontières de Confiance](#3-séparation-cryptographique-des-frontières-de-confiance)
  - [4. Arbitrages Structurels Majeurs](#4-arbitrages-structurels-majeurs)
- **PARTIE II — SPÉCIFICATION TECHNIQUE, MATHÉMATIQUES, CODE GO, KUBERNETES ET EXPLOITATION**
  - [5. Architecture Globale & Chemin de Données Complet (Bout-en-Bout)](#5-architecture-globale--chemin-de-données-complet-bout-en-bout)
  - [6. Cycle de Vie du Média (`media_service` : S3, L1/L2/L3 & Table `content.media`)](#6-cycle-de-vie-du-média-media_service--s3-l1l2l3--table-contentmedia)
    - [6.1 Upload, Encodage AVIF & Quarantaine TrustScore](#61-upload-encodage-avif--quarantaine-trustscore)
    - [6.2 Activation Out-of-Band & Protocole 2-Phase Anti-Orphelins S3](#62-activation-out-of-band--protocole-2-phase-anti-orphelins-s3)
    - [6.3 Cascade d'Hydratation L1 Redis → L2 MongoDB → L3 PostgreSQL & Auto-Guérison](#63-cascade-dhydratation-l1-redis--l2-mongodb--l3-postgresql--auto-guérison)
  - [7. Génération des Autorisations & Capacité Cryptographique Opaque](#7-génération-des-autorisations--capacité-cryptographique-opaque)
    - [7.1 Points d'Entrée Métier : Hydratation de Flux vs Re-Signature `/media/sign`](#71-points-dentrée-métier--hydratation-de-flux-vs-re-signature-mediasign)
    - [7.2 Matrice de Sécurité Contextuelle Zero-Trust & Bouclier Modération](#72-matrice-de-sécurité-contextuelle-zero-trust--bouclier-modération)
    - [7.3 Contrat Cryptographique de la Capacité Opaque `?cap=<opaque>` & Signature Asymétrique Ed25519](#73-contrat-cryptographique-de-la-capacité-opaque-capopaque--signature-asymétrique-ed25519)
  - [8. Modèle Mathématique Complet du Tatouage Numérique (`BCH5 + CRC-8 + Koch-Zhao DCT`)](#8-modèle-mathématique-complet-du-tatouage-numérique-bch5--crc-8--koch-zhao-dct)
    - [8.1 Arithmétique dans GF(2^7) & Code Correcteur Systématique BCH(127, 92, t=5)](#81-arithmétique-dans-gf27--code-correcteur-systématique-bch127-92-t5)
    - [8.2 Anatomie Bit-à-Bit de la Trame v2 (128 bits) & Vecteurs Dorés](#82-anatomie-bit-à-bit-de-la-trame-v2-128-bits--vecteurs-dorés)
    - [8.3 Décodage Algébrique : Syndromes, Berlekamp-Massey & Recherche de Chien](#83-décodage-algébrique--syndromes-berlekamp-massey--recherche-de-chien)
    - [8.4 Stéganographie Fréquentielle Koch-Zhao dans le Domaine DCT-2D 8×8](#84-stéganographie-fréquentielle-koch-zhao-dans-le-domaine-dct-2d-88)
    - [8.5 Vote Souple Multi-Tuiles, Budget Spatial & Équation d'Exhaustion 61-bit](#85-vote-souple-multi-tuiles-budget-spatial--équation-dexhaustion-61-bit)
  - [9. Service Serverless Isolé (`serverless/watermark`), HiLo & Ingestion Locale (`:8081`)](#9-service-serverless-isolé-serverlesswatermark-hilo--ingestion-locale-8081)
    - [9.1 Isolation Stricte du Module Go & Exécution Zero-Disk](#91-isolation-stricte-du-module-go--exécution-zero-disk)
    - [9.2 Pipeline HTTP `GET /process` : Vérification, MinIO S3 & AVIF en RAM](#92-pipeline-http-get-process--vérification-minio-s3--avif-en-ram)
    - [9.3 Allocateur HiLo 61-bit PostgreSQL, Préfetch & Single-Flight `DeliveryScope`](#93-allocateur-hilo-61-bit-postgresql-préfetch--single-flight-deliveryscope)
    - [9.4 Séparation Critique vs Non-Critique : Transaction SQL vs QueueDB Write-Behind](#94-séparation-critique-vs-non-critique--transaction-sql-vs-queuedb-write-behind)
    - [9.5 Protocole Authentifié `worker-ingest` (`:8081`), Localité DC & Anti-Rejeu](#95-protocole-authentifié-worker-ingest-8081-localité-dc--anti-rejeu)
  - [10. Investigation Forensique & Rétrocompatibilité (`cmd/admin`)](#10-investigation-forensique--rétrocompatibilité-cmdadmin)
  - [11. Infrastructure Kubernetes, Sécurité Réseau & Observabilité Prometheus](#11-infrastructure-kubernetes-sécurité-réseau--observabilité-prometheus)
  - [12. Stratégie de Tests Automatisés & Validation Cross-Module](#12-stratégie-de-tests-automatisés--validation-cross-module)
  - [13. Cartographie Complète du Code (Liens GitHub Directs)](#13-cartographie-complète-du-code-liens-github-directs)
  - [14. Runbook Opérationnel : Rotation de Clés, Migration v1 → v2 & Diagnostic](#14-runbook-opérationnel--rotation-de-clés-migration-v1--v2--diagnostic)

---

# PARTIE I — GENÈSE, RÉFLEXION ET ARBITRAGES ARCHITECTURAUX

## 1. Problématique & Enjeux : Traçabilité Forensique Zero-Trust à Faible Latence

Dans un réseau social à contenu privé (cercles d'amis, messagerie chiffrée en transit, communautés privées), **contrôler qui télécharge une image ne suffit pas** : dès qu'un utilisateur autorisé reçoit les pixels sur son terminal, il peut faire une capture d'écran, enregistrer le fichier et le rediffuser à l'extérieur.

Le système de watermarking de `numan-backend` répond à **quatre exigences contradictoires** :

1. **Zero-Trust sur les URLs d'images (zéro accès S3 public pour les médias utilisateurs) :** Le bucket privé MinIO (`numan-bucket`) n'est jamais exposé directement aux clients. Chaque image affichée dans un post, une conversation ou un profil passe par une autorisation signée à courte durée de vie, vérifiée en fonction du contexte exact (`Post`, `Conversation`, `Avatar`) et de l'état de modération (`Public`, `Quarantaine`, `Rejeté`).
2. **Latence API principale < 5 ms :** Les services métier (`get_post`, `get_messages`, `get_profile`, `map_service`, etc.) ne doivent **jamais** décoder/ré-encoder d'images ni écrire en base synchrone lors de la construction d'un fil d'actualité ou d'une conversation. La génération d'autorisation doit être purement cryptographique en mémoire RAM après résolution L1 (`Redis Tier 2 Object Pool`).
3. **Tatouage invisible résilient aux recompressions (AVIF / JPEG / PNG) :** Le filigrane doit survivre aux recompressions destructives, aux captures ou exports sans altérer la chrominance perçue, tout en étant **suffisamment compact** pour tenir même sur de petites images (avatars, miniatures).
4. **Isolation stricte du plan de traitement média (`serverless/watermark`) :** Le service HTTP qui reçoit le trafic public de téléchargement d'images et exécute le codec AVIF/DCT (surface d'attaque parseurs d'images + CPU intensif) ne doit posséder **aucun accès direct** aux bases de données (PostgreSQL, MongoDB, Redis), ni aux secrets JWT/HMAC clients, ni au droit d'écriture S3.

---

## 2. Pourquoi le Watermark v2 (`Ed25519 + HiLo 61-bit + BCH5 + DCT`) ?

L'architecture historique (**v1 legacy**) encodait directement dans la DCT une chaîne ASCII de type `A:<author_id>|P:<post_id>|R:<reader_id>|T:<timestamp>` sans code correcteur d'erreurs ni signature asymétrique. Cette approche présentait quatre limites critiques :

1. **Payload trop long (~300 à 400 bits) :** Impossible à embarquer de façon redondante sur de petites images (une trame de 320 bits exige déjà $320$ blocs $8 \times 8$, soit au minimum $20\,480$ pixels sans aucun tuilage).
2. **Zéro tolérance aux erreurs de bits :** Un seul bit inversé par quantification AVIF ou redimensionnement corrompait la chaîne ASCII (`A:...|R:...`).
3. **Paramètres d'URL lisibles et forgeables si secret partagé :** Des query params en clair (`?key=...&author=...&reader=...&sig=...`) exposaient les identifiants internes et l'arborescence S3 dans les logs proxy/CDN, et une signature HMAC symétrique permettait théoriquement à un pod watermark compromis de forger des autorisations.
4. **Incompatibilité du Snowflake 63-bit pour l'identifiant embarqué :** Le générateur Snowflake du backend ([`snowflake_constant.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/variables/snowflake_constant.go)) encode `41 bits timestamp_ms + 10 bits nodeID + 12 bits sequence` (`TimeShift = 22`). Le tronquer à 61 bits ne laisserait que $61 - 22 = 39$ bits de timestamp ($\approx 17{,}4$ ans depuis 2024, épuisement en **mai 2041**) et supposerait un `NODE_ID` statique incompatible avec l'autoscaling horizontal de pods serverless.

**La réponse architecturale v2** dissocie totalement l'identité embarquée dans les pixels de ses métadonnées métier :

- Dans les pixels, on n'embarque **qu'un entier canonique monotone de 61 bits** (`watermark_id` $\in [1, 2^{61}-1]$) protégé par **CRC-8** + **$\text{BCH}(127, 92, t=5)$** dans une trame fixe de **128 bits** (16 octets), tuilée jusqu'à **16 fois**.
- En base PostgreSQL ([`content.watermark_deliveries`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L3923-L3945)), cet entier `watermark_id` pointe de façon immuable vers le tuple complet `(media_id, media_version_or_etag, author_id, recipient_id, context_type, context_id, issued_at, rendered_at, datacenter_id)`.

---

## 3. Séparation Cryptographique des Frontières de Confiance

Quatre frontières cryptographiques hermétiques structurent le système :

| Frontière | Émetteur | Récepteur / Vérificateur | Mécanisme Cryptographique | Secrets Kubernetes |
| :--- | :--- | :--- | :--- | :--- |
| **1. Client ↔ API** | App Mobile / Web | Pods `api` / `websocket` | JWT + Ratchet HMAC rotatif | `numan-app-secrets` (`JWT_SECRET`, `HMAC_SECRET`) |
| **2. API → Watermark (Capacité)** | `api` / `websocket` via [`media_service`](https://github.com/QuentinRegnier/nubo-backend/tree/main/server/internal/service/media_service) | `serverless/watermark` (`GET /process?cap=...`) | **Signature asymétrique Ed25519** (clé privée côté API, anneau de clés publiques côté watermark) | [`secret-templates.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/01-config/secret-templates.yaml) : `numan-watermark-signing-secrets` ↔ `numan-watermark-verify-secrets` |
| **3. Watermark → Worker Ingest** | `serverless/watermark` | `worker-ingest` (`:8081` local DC) | **HMAC-SHA256** dédié + **SHA-256 du corps** + Timestamp ($\pm 60\text{ s}$) + Nonce Redis (`SET NX EX`) + `X-Numan-Datacenter` | `numan-watermark-ingest-secrets` (Watermark + pods `worker-ingest-capable` uniquement) |
| **4. Watermark → MinIO Hot** | `serverless/watermark` | `minio-hot:9000` | Credentials IAM dédiés **Read-Only** (`s3:GetObject` sur bucket privé `/*` uniquement) | `minio-hot-watermark-ro` ([`bucket-init-jobs.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/04-storage/bucket-init-jobs.yaml#L100-L108)) |

> **Invariant de moindre privilège :** `Deployment/watermark` ([`k8s/05-apps/watermark.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/05-apps/watermark.yaml)) ne monte **jamais** de DSN PostgreSQL, ni MongoDB, ni Redis, ni `JWT_SECRET`, ni `HMAC_SECRET`, ni SMTP, ni `minio-legal-vault`, ni le ConfigMap global `numan-config`. Même en cas de RCE dans le décodeur AVIF, un attaquant ne peut ni forger une URL pour un autre utilisateur (absence de clé privée Ed25519), ni modifier/supprimer des fichiers sur S3, ni lire les bases de données.

---

## 4. Arbitrages Structurels Majeurs

| Décision | Option Rejetée | Option Retenue & Justification |
| :--- | :--- | :--- |
| **Signature des URLs de capacité** | HMAC-SHA256 symétrique partagé entre l'API et le service Watermark | **Ed25519 asymétrique par défaut** ([`watermark_capability.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/security/watermark_capability.go), [`capability.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/capability.go)) : l'API détient la clé privée, le service Watermark ne détient que la clé publique. Un pod Watermark compromis ne peut forger aucune capacité. (`hmac-sha256` reste disponible en fallback opérationnel avec TTL court). |
| **Résolution du `watermark_id` avant rendu** | Allouer un ID en RAM et écrire l'attribution de manière asynchrone *après* l'envoi de l'image | **Split strict Chemin Critique vs Non-Critique** : `POST /internal/watermark/v1/resolve` exécute un `INSERT ... ON CONFLICT DO UPDATE RETURNING` synchrone dans PostgreSQL **avant** tout rendu d'image ([`func_resolve_watermark_delivery.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_resolve_watermark_delivery.go)). Un crash Redis/worker ne peut **jamais** produire une image tatouée non traçable. Seule la télémétrie post-rendu (`rendered_at`, `render_count`, `duration_ms`) passe par Redis QueueDB Write-Behind. |
| **Identifiant 61-bit** | Réutiliser le Snowflake 63-bit tronqué à 61 bits | **Allocateur HiLo durable PostgreSQL** (`content.watermark_id_allocator` + `content.watermark_id_leases`) avec baux locaux en RAM de `1 000` IDs et préfetch asynchrone à $\le 20\%$ ou $\le 60\text{ s}$. Garantit l'unicité stricte multi-pods sans dépendre d'un ordinal `NODE_ID` ni saturer en 2041. |
| **Code correcteur d'erreurs** | Chaîne ASCII brute (v1) ou répétition majoritaire simple sans algèbre | **Trame fixe 128 bits = 61 bits ID + CRC-8 (`0x07`) + $\text{BCH}(127, 92, t=5)$ + parité paire** ([`bch5.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/bch5.go)). Corrige jusqu'à 5 erreurs aléatoires par tuile après vote souple sur jusqu'à 16 tuiles, et rejette les faux positifs via CRC-8. |
| **Couplage Code `server/` ↔ `serverless/watermark/`** | Monorepo avec imports Go directs entre `server/internal/...` et `serverless/watermark/` | **Deux modules Go indépendants (`go.mod` séparés)** sans directive `replace`, vérifiés par garde AST ([`isolation_guard_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/isolation_guard_test.go)) et vecteurs de test dorés partagés entre [`codec_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/codec_test.go) et [`watermarkcodec/codec_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/watermarkcodec/codec_test.go). |
| **Traitement d'image sur disque vs RAM** | Écrire des fichiers temporaires `/tmp/*.avif` pour appeler un binaire externe (`libavif`) | **100 % Zero-Disk en RAM** via `github.com/gen2brain/avif` ([`avif.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/image/avif.go)) + `readOnlyRootFilesystem: true`, plafonné à `25 MiB` en entrée S3 et `64 MP` décodés. |

---

# PARTIE II — SPÉCIFICATION TECHNIQUE, MATHÉMATIQUES, CODE GO, KUBERNETES ET EXPLOITATION

## 5. Architecture Globale & Chemin de Données Complet (Bout-en-Bout)

Le diagramme suivant retrace l'intégralité du cycle de vie, depuis la création physique du média jusqu'à son affichage tatoué chez le lecteur et son audit forensique éventuel :

```mermaid
sequenceDiagram
    autonumber
    actor Author as Auteur (Client)
    participant API as Backend API / WS<br/>(server/)
    participant L1 as Redis L1<br/>(Tier 2 Objects + Tier 1 Core)
    participant L2 as MongoDB L2
    participant L3 as PostgreSQL L3<br/>(content.media + watermark_*)
    participant S3 as MinIO Hot<br/>(numan-bucket)
    actor Reader as Lecteur (Client)
    participant Ingress as Traefik Ingress<br/>(RequestPath dropped)
    participant WM as Serverless Watermark<br/>(:8080, Zero-Disk)
    participant Ingest as Worker Ingest<br/>(:8081, Local DC)

    Note over Author,S3: PHASE 1 — Upload & Activation Out-of-Band
    Author->>API: POST /media/upload (image multipart)
    API->>API: Decode + Lanczos <=1920px + Encode AVIF (Q=65)
    API->>S3: PutObject users/{owner}/media/{uuid}.avif
    API->>L1: SetMediaInObjectCache (visibility=0 ou 2)
    API->>L1: EnqueueDB(EntityMedia, ActionCreate, TargetAll)
    L1-->>L2: Batch Worker Mongo (media)
    L1-->>L3: Batch Worker Postgres COPY IN (content.media)
    Author->>API: Création Post / Message -> ActivateMediaBatch / ActivateMediaForMessage
    API->>L1: Update visibility=1 (ou 2 si TrustScore < 0.40) + EnqueueDB

    Note over Reader,API: PHASE 2 — Demande d'Autorisation (Flux Push ou POST /media/sign)
    Reader->>API: GET Post / GET Messages / POST /media/sign
    API->>L1: FormatMediaViewsCascade (MGET) / GetMediaFromObjectCache
    alt Cache Miss L1
        API->>L2: MongoGetMediaByID -> Réhydratation L1 synchrone
        alt Cache Miss L2
            API->>L3: SELECT FROM content.get_media($1) -> Réhydratation L1 + L2 async
        end
    end
    API->>API: Vérif Visibility == 1 + Matrice Zero-Trust (LeftPost / LeftMember / Avatar)
    API->>API: Signe claims JSON en Ed25519 -> ?cap=<payloadB64>.<sigB64> (TTL 300s)
    API-->>Reader: Payload JSON (MediaView / SignMediaOutput avec URL opaque)

    Note over Reader,Ingest: PHASE 3 — Téléchargement, Résolution Canonique, S3 & Tatouage AVIF/DCT/BCH5
    Reader->>Ingress: GET /process?cap=<opaque>
    Ingress->>WM: Forward HTTP (headers privacy injectés)
    WM->>WM: Vérif Ed25519 (clé publique) + claims + TTL + anti-traversal
    WM->>WM: Check Cache Canonique RAM (TTL 5m) + Single-Flight DeliveryScope
    opt Cache Miss Canonique
        opt Bail HiLo épuisé / <=20%
            WM->>Ingest: POST /internal/watermark/v1/id-leases (HMAC+SHA256+Nonce+DC)
            Ingest->>L3: content.func_allocate_watermark_id_lease() FOR UPDATE
            Ingest-->>WM: Range [start_id .. end_id] (1000 IDs)
        end
        WM->>Ingest: POST /internal/watermark/v1/resolve (candidate_id + scope)
        Ingest->>L3: INSERT ... ON CONFLICT DO UPDATE RETURNING watermark_id
        Ingest-->>WM: Canonical 61-bit watermark_id (commit durable avant rendu)
    end
    WM->>S3: GetObject(objectKey) via IAM Read-Only (<= 25 MiB en RAM)
    S3-->>WM: Source AVIF bytes
    WM->>WM: DecodeAVIF -> EncodeFrameBits(BCH5+CRC8) -> Koch-Zhao DCT 8x8 -> EncodeAVIF
    WM-->>Ingress: 200 OK (image/avif, Cache-Control: private, no-store)
    Ingress-->>Reader: Image AVIF tatouée
    WM--)Ingest: Async POST /internal/watermark/v1/render-events (status=2, duration_ms)
    Ingest->>L1: EnqueueDB(EntityWatermarkDelivery, ActionUpdate, TargetPostgres)
    L1-->>L3: Batch Worker -> content.func_record_watermark_render_event()
```

---

## 6. Cycle de Vie du Média (`media_service` : S3, L1/L2/L3 & Table `content.media`)

Avant même qu'une autorisation de lecture puisse être émise, le média doit exister dans le registre multi-tiers (`content.media`) et sur MinIO S3.

### 6.1 Upload, Encodage AVIF & Quarantaine TrustScore

Lorsqu'un client appelle `POST /media/upload`, le handler [`UploadMediaHandler`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/handlers/media_handlers/upload_media_handler.go) génère un identifiant Snowflake 63 bits (`pkg.GenerateID()`), évalue le palier de confiance (`TrustScore`) de l'appelant en $O(1)$ depuis Redis (via `cache_service.GetUserLite` ou le flag `force_quarantine` posé par `TrustScoreMiddleware`), et délègue à [`UploadMediaWithStatusAndIAScore`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/upload_media_service.go#L41-L183) :

1. **Analyse d'en-tête & Garde Mémoire :** `image.DecodeConfig` vérifie que le flux est une image valide et que $W \times H \le \text{MediaMaxPixels}$ ($2000 \times 2000 = 4\,000\,000$ pixels, cf. [`media_constants.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/variables/media_constants.go#L22)).
2. **Redimensionnement & Transcodage AVIF :** Si $W > \text{MediaMaxWidth}$ ($1920$ px), réduction homothétique par filtre **Lanczos** (`imaging.Resize`), puis encodage AVIF en RAM (`Quality = 65`, `Speed = 5` via `github.com/gen2brain/avif`).
3. **Stockage S3/MinIO Privé :** Upload synchrone vers `MINIO_BUCKET_NAME` (`numan-bucket` par défaut) sous la clé `users/<ownerID>/media/<uuid>.avif` (`Content-Type: image/avif`).
4. **Validation & Provisionnement L1 + Write-Behind :** Construction du [`MediaPayload`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/media_models/mediaPayload.go#L12-L20), validation (`Validate()`), écriture synchrone dans le **Tier 2 Object Pool Redis** via [`SetMediaInObjectCache`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/cache_service/object_cache_service/object_cache_media_service.go#L18-L25) (collection [`redis.Media`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/redis/collections.go#L159), préfixe `object_cache:media`, TTL glissant `StandardTTL = 7 jours`), et enfilage Write-Behind via `redis.EnqueueDB(..., redis.EntityMedia, redis.ActionCreate, ..., redis.TargetAll)`. En cas d'échec d'`EnqueueDB`, un **rollback S3 immédiat** (`RemoveObject`) supprime le fichier orphelin.

*(Note : Les assets publics d'articles éditoriaux suivent une voie distincte via [`UploadAdminArticleAsset`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/upload_media_service.go#L191-L340) vers le bucket public `MINIO_PUBLIC_BUCKET_NAME` sous `articles/<uuid>.<ext>` et sont servis directement via [`GeneratePublicMediaURL`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go#L57-L83) sans passer par le service watermark.)*

### 6.2 Activation Out-of-Band & Protocole 2-Phase Anti-Orphelins S3

À l'upload, un média utilisateur reste à l'état « fantôme » (`Visibility = 0` `Pending`, ou `2` `Quarantine` si `TrustScore < 0.40`, constante [`TrustThresholdStandard`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/variables/trust_score_constants.go#L49)). Lorsqu'il est rattaché à une entité métier :

- **Posts ([`ActivateMediaBatch`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/activate_media_service.go#L33-L96)) :** Vérifie `mediaPayload.OwnerID == ownerID` (Zero-Trust) et que le média n'est pas `Rejected` (`-2`). Passe `Visibility` à `1` (`Public`) — ou maintient `2` (`Quarantine`) si l'auteur est sous le seuil de confiance — puis met à jour L1 et enfile `ActionUpdate` vers `TargetAll`.
- **Messages privés ([`ActivateMediaForMessage`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/activate_media_service.go#L168-L199)) :** Active directement en `Visibility = 1` (sans quarantaine bloquante) et retourne `IAScore` pour l'évaluation du signalement automatique.
- **Désactivation & Purge ([`DeactivateMediaBatch`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/activate_media_service.go#L100-L144) & [`media_cleanup_worker.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/media_cleanup_worker.go)) :** Baisse la visibilité à `-1` (`SoftDeleted`). Lors du Hard Delete, [`postgres_batch.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/postgres_batch.go#L1040-L1046) applique le protocole 2-phase anti-orphelins S3 : marquage `visibility = -3` (`func_mark_media_pending_hard_delete`), suppression physique sur MinIO, puis confirmation SQL [`FuncConfirmMediaHardDelete`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_delete_orphan_media.go#L100).

**Table PostgreSQL L3 [`content.media`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L227-L237) et Mapper Write-Behind [`mediaMapper`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/mappers.go#L477-L511) :**

| Colonne SQL | Type PostgreSQL | Champ Go (`MediaPayload`) | Rôle & Contraintes |
| :--- | :--- | :--- | :--- |
| `id` | `bigint PRIMARY KEY` | `ID` | Identifiant Snowflake 63 bits |
| `owner_id` | `bigint REFERENCES auth.users(id) ON DELETE SET NULL` | `OwnerID` | Propriétaire légitime (`NULL` possible après effacement RGPD) |
| `storage_path` | `text` | `StoragePath` | Chemin objet S3 (`users/<id>/media/<uuid>.avif`) |
| `visibility` | `smallint NOT NULL DEFAULT 0` | `Visibility` | `-3` Purge 2-phase, `-2` Rejeté, `-1` Soft-Deleted, `0` Pending, `1` Public, `2` Quarantaine |
| `ia_score` | `double precision NOT NULL DEFAULT 0.0` | `IAScore` | Score NSFWJS `[0.0, 1.0]` (`CHECK (ia_score >= 0.00 AND ia_score <= 1.00)`) |
| `purge_claimed_at` | `bigint` | — | Horodatage du bail de purge 2-phase S3 (exclusif SQL) |
| `created_at` | `bigint NOT NULL DEFAULT util.now_ms()` | `CreatedAt` | Epoch millisecondes |
| `updated_at` | `bigint NOT NULL DEFAULT util.now_ms()` | `UpdatedAt` | Epoch millisecondes (sert à dériver `media_version_or_etag`) |

### 6.3 Cascade d'Hydratation L1 Redis → L2 MongoDB → L3 PostgreSQL & Auto-Guérison

Toute résolution d'un `mediaID` dans `media_service` passe par [`getMediaCascade`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go#L345-L390) :

1. **L1 — Redis Tier 2 Object Pool ([`GetMediaFromObjectCache`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/cache_service/object_cache_service/object_cache_media_service.go#L29-L46)) :** Lecture $O(1)$ MsgPack sur la collection `redis.Media` (`object_cache:media`). Rejette immédiatement en `404 Not Found` si `Visibility == -1` (`MediaVisibilitySoftDeleted`).
2. **L2 — MongoDB Warm Storage ([`MongoGetMediaByID`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/mongo/func_get_media_by_id.go#L13-L44)) :** Sur *Cache Miss* L1, interroge la collection Mongo `Media` (`{"id": mediaID}`) et **réhydrate L1 de façon synchrone** via `SetMediaInObjectCache`.
3. **L3 — PostgreSQL Cold Storage ([`FuncGetMedia`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_get_media.go#L13-L68)) :** Sur *Cache Miss* L2, exécute sur le Read Replica (`postgres.ReadDB()`) la fonction stockée [`content.get_media($1)`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L1129-L1136) :
   ```sql
   SELECT id, owner_id, storage_path, visibility, created_at, updated_at
   FROM content.get_media($1)
   ```
   - Rejette en `404` si `sql.ErrNoRows` ou `Visibility == -1`, et en `403 Forbidden` (`CodeMediaRejected`) si `Visibility == -2`.
   - Si trouvé, déclenche une **auto-guérison L1 synchrone** (`SetMediaInObjectCache`) et une **auto-guérison L2 asynchrone** en goroutine via `redis.EnqueueDB(bgCtx, m.ID, m.OwnerID, redis.EntityMedia, redis.ActionUpdate, m, redis.TargetMongo)`.

---

## 7. Génération des Autorisations & Capacité Cryptographique Opaque

### 7.1 Points d'Entrée Métier : Hydratation de Flux vs Re-Signature `/media/sign`

Il existe **deux chemins** dans le backend qui produisent une URL de capacité signée [`MediaView`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/media_models/media_view.go) pour un utilisateur `readerID` :

1. **Chemin « Push / Hydratation de DTO » (Services de lecture) :**
   Lorsque n'importe quel service métier assemble sa réponse (ex. [`get_post_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/post_service/get_post_service.go#L114-L121), [`get_messages_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/message_service/get_messages_service.go#L133-L165), [`sync_messages_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/sync_service/sync_messages_service.go#L128), [`get_profile_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/profile_service/get_profile_service.go#L161), [`poi_fetch_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/map_service/poi_fetch_service.go#L158), etc.), il appelle :
   - [`FormatMediaViewsCascade(ctx, mediaIDs, authorID, contextID, readerID)`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go#L278-L337) pour les tableaux de médias (ex. carrousel d'un post ou batch de POIs) : réalise **un seul `MGET` Cluster-Safe** via `redis.Media.GetMany(ctx, mediaIDs)` en L1 pour éliminer le problème $N+1$, filtre `Visibility == MediaVisibilityPublic`, signe les URLs en RAM, et ne bascule sur la cascade individuelle L1→L2→L3 que pour les `mediaID` en *miss* L1.
   - [`GenerateMediaViewCascade(ctx, targetMediaID, authorID, contextID, readerID)`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go#L219-L225) pour un média unitaire (avatar, pièce jointe d'un message, couverture de widget), qui infère `ContextTypeAvatar (0)` si `contextID == 0` ou `ContextTypePost (1)` si `contextID > 0`, ou [`GenerateMediaViewWithContextCascade`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go#L228-L274) pour forcer explicitement le `context_type`.
2. **Chemin « Pull / Re-signature à la demande » (`POST /media/sign`) :**
   Lorsque la capacité opaque d'une image déjà affichée a expiré (`TTL = 300 s`, réponse `410 Gone`), le client appelle la route sécurisée `POST /media/sign` ([`routes.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/routes.go#L233)), protégée par JWT + Ratchet HMAC, qui exécute [`SignMediaHandler`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/handlers/media_handlers/sign_media_handler.go) → [`GetSignedURLForClient`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/get_signed_url_service.go#L20-L112).

### 7.2 Matrice de Sécurité Contextuelle Zero-Trust & Bouclier Modération

Dans [`GetSignedURLForClient`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/get_signed_url_service.go), la validation suit quatre barrières strictes avant d'émettre la moindre signature :

1. **Validation d'entrée & Anti-Ambiguïté ([`SignMediaInput.Validate`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/media_models/sign_media_io_models.go#L15-L36)) :** `MediaID > 0`, `PostID >= 0`, `ConversationID >= 0`, et interdiction absolue d'avoir `PostID > 0 && ConversationID > 0` (`400 AMBIGUOUS_CONTEXT`).
2. **Bouclier de Modération (`Visibility`) :**
   - `Visibility == 2` (`Quarantine`) → `403 Forbidden` (`CodeMediaUnderReview`).
   - `Visibility == -2` (`Rejected`) → `403 Forbidden` (`CodeMediaRejected`).
   - `Visibility != 1` (`Public`) → `404 Not Found` (`CodeNotFound`).
3. **Matrice Contextuelle :**
   - **Cas Post (`PostID > 0`) :** Appelle [`security_service.LeftPost`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/security_service/left_post_service.go) et vérifie impérativement **`pkg.Exists(postPayload.MediaIDs, input.MediaID)`** (contrôle anti-usurpation empêchant de signer un média privé d'un autre utilisateur en prétextant un `post_id` accessible). Fixe `ct = 1`, `cid = PostID`.
   - **Cas Conversation (`ConversationID > 0`) :** Appelle [`security_service.LeftMember`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/security_service/left_member_service.go) et vérifie `memberPayload.Role >= 0` (ni banni `-2`, ni parti `-1`). Fixe `ct = 2`, `cid = ConversationID`.
   - **Cas Avatar public (`PostID == 0 && ConversationID == 0`) :** Fixe `ct = 0`, `cid = 0`.
4. **Dérivation de version canonique ([`deriveMediaVersionOrETag`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go#L175-L181)) :** Produit `"v1:<UpdatedAt>"` (ou `CreatedAt` si `UpdatedAt <= 0`), garantissant qu'un remplacement du média change le scope canonique dans PostgreSQL.

### 7.3 Contrat Cryptographique de la Capacité Opaque `?cap=<opaque>` & Signature Asymétrique Ed25519

[`generateWatermarkedURL`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go#L186-L215) charge la configuration API-only via [`LoadWatermarkSignerConfigFromEnv`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/security/watermark_capability.go#L89-L174) (qui **fail-closed** en `503 WATERMARK_CONFIG_ERROR` si `WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY` est absente en production, sans jamais se rabattre sur `JWT_SECRET` ni `HMAC_SECRET`), puis appelle [`IssueWatermarkCapability`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/security/watermark_capability.go#L215-L286).

Format de l'URL produite par [`BuildWatermarkCapabilityURL`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/security/watermark_capability.go#L289-L292) :

```text
https://<WATERMARK_API_URL>/process?cap=<base64url(JSON_claims)>.<base64url(ed25519_sig)>
```

Structure exacte du payload JSON [`WatermarkCapabilityClaims`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/security/watermark_capability.go#L33-L49) (identique fil-à-fil à [`CapabilityClaims`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/capability.go#L29-L45)) :

| Champ JSON | Type | Contrainte / Valeur | Signification Métier & Sécurité |
| :--- | :--- | :--- | :--- |
| `v` | `int` | `1` | Version du contrat de capacité |
| `aud` | `string` | `"numan-watermark"` | Audience cible stricte |
| `m` | `string` | `"GET"` | Méthode HTTP autorisée (verrouillée) |
| `mid` | `int64` | `> 0` | `media_id` autoritaire (`content.media.id`) |
| `ok` | `string` | `users/...` | Clé objet S3 dans le bucket privé (`ObjectKey`) |
| `oe` | `string` | `"v1:<ms>"` | Version / ETag logique du média (`ObjectETag`) |
| `wid` | `int64` | optionnel (`0` par défaut) | `watermark_id` 61-bit pré-résolu si connu (`omitempty`) |
| `aid` | `int64` | `> 0` | `author_id` (propriétaire / émetteur du contenu) |
| `rid` | `int64` | `> 0` | `recipient_id` (lecteur authentifié — cible forensique) |
| `ct` | `int16` | `0`, `1`, `2` | `context_type` (`0`=Avatar, `1`=Post, `2`=Conversation) |
| `cid` | `int64` | `>= 0` (`> 0` si `ct != 0`) | `context_id` (`0`, `post_id` ou `conversation_id` / `message_id`) |
| `iat` | `int64` | Epoch secondes | Horodatage d'émission |
| `exp` | `int64` | `iat + TTL` | Expiration (`TTL` défaut `300 s`, plafond dur `3600 s`) |
| `kid` | `string` | ex. `"wm-v1"` | Identifiant de clé active pour rotation sans coupure |
| `jti` | `string` | 12 octets `crypto/rand` en `base64url` | Nonce unique / clé d'idempotence de la capacité |

La signature Ed25519 (64 octets) est calculée directement sur la chaîne ASCII `payloadB64` (`ed25519.Sign(privKey, []byte(payloadB64))`), puis encodée en `base64.RawURLEncoding` (sans padding `=`).

---

## 8. Modèle Mathématique Complet du Tatouage Numérique (`BCH5 + CRC-8 + Koch-Zhao DCT`)

L'algorithme est implémenté à l'identique dans deux modules isolés : [`serverless/watermark/internal/codec/`](https://github.com/QuentinRegnier/nubo-backend/tree/main/serverless/watermark/internal/codec) (embarquement & extraction) et [`server/internal/pkg/watermarkcodec/`](https://github.com/QuentinRegnier/nubo-backend/tree/main/server/internal/pkg/watermarkcodec) (extraction forensique CLI + vérification).

### 8.1 Arithmétique dans GF(2^7) & Code Correcteur Systématique BCH(127, 92, t=5)

Le code correcteur d'erreurs opère sur le corps fini binaire $GF(2^7)$ de longueur de bloc $n = 2^7 - 1 = 127$ bits, de dimension $k = 92$ bits d'information, avec $n - k = 35$ bits de parité et une capacité de correction garantie de **$t = 5$ erreurs aléatoires** par mot de code ($d_{\min} \ge 2t + 1 = 11$).

- **Polynôme primitif de construction de $GF(2^7)$** (`bchPrimPoly = 0x89`) :
  $$
  p(x) = x^7 + x^3 + 1 \quad \Longleftrightarrow \quad (10001001)_2 = \text{0x89}
  $$
  Soit $\alpha$ une racine primitive de $p(x)$ dans $GF(2^7)$ ($\alpha^7 = \alpha^3 + 1$). Les tables `gfExp` ($\alpha^i$, $i \in [0, 253]$) et `gfLog` ($\log_\alpha(x)$) sont précalculées dans `init()` ([`bch5.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/bch5.go#L41-L54)) :
  $$
  a \otimes b = \alpha^{(\log_\alpha a + \log_\alpha b) \bmod 127}, \qquad a^{-1} = \alpha^{127 - \log_\alpha a}
  $$

- **Polynôme générateur $g(x)$ de degré $n - k = 35$** (`g_mask = 0xca76024d7`, `bchGenPolyLow = 0x4a76024d7`) :
  $g(x)$ est le plus petit commun multiple des polynômes minimaux $M_1(x), M_3(x), M_5(x), M_7(x), M_9(x)$ sur $GF(2)$ (chacun de degré $7$, $5 \times 7 = 35$), ayant pour racines $\alpha^1, \alpha^2, \dots, \alpha^{10}$ :
  $$
  g(x) = \prod_{j \in \{1,3,5,7,9\}} M_j(x) = x^{35} + \sum_{i=0}^{34} g_i x^i, \qquad \deg(g) = 35
  $$

- **Encodage systématique** ([`bchEncode`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/bch5.go#L204-L220)) :
  Soit $D(x) = \sum_{i=0}^{91} d_i x^{91-i}$ le polynôme associé aux $k = 92$ bits d'information. On calcule le reste de la division euclidienne dans $\mathbb{F}_2[x]$ par LFSR :
  $$
  R(x) = \big(x^{35} \cdot D(x)\big) \bmod g(x) = \sum_{j=0}^{34} r_j x^{34-j}
  $$
  Le mot de code systématique de $127$ bits est :
  $$
  C(x) = x^{35} \cdot D(x) + R(x) \quad \Longrightarrow \quad g(x) \mid C(x) \iff C(\alpha^j) = 0 \;\;\forall j \in \{1, \dots, 10\}
  $$

### 8.2 Anatomie Bit-à-Bit de la Trame v2 (128 bits) & Vecteurs Dorés

La trame v2 complète occupe exactement **128 bits = 16 octets** ([`EncodeFrameBits`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/bch5.go#L95-L124)) :

```text
+---------------+---------+-------+-------------------------------+---------+-------------------------+------+
| Magic 0x4E57  | Ver 0x2 | Flags |  Canonical 61-bit watermark_id|  CRC-8  | BCH(127, 92, t=5) Parity| Par. |
|  bits 0..15   |  16..19 | 20..22|         bits 23..83           |  84..91 |      bits 92..126       | 127  |
|   (16 bits)   | (4 bits)|(3 b.) |          (61 bits)            | (8 bits)|        (35 bits)        |(1 b.)|
+---------------+---------+-------+-------------------------------+---------+-------------------------+------+
|<----------------------- k = 92 bits d'information (D(x)) ---------------->|
|<---------------------------------- n = 127 bits BCH -------------------------------------------------->|
|<------------------------------------- 128 bits = 16 octets ------------------------------------------------->|
```

- **Bits `0..83` (84 bits) :** En-tête `0x4E57` (`"NW"`), version `0x2`, flags `0b000`, et entier canonique `watermark_id` $\in [1, 2^{61}-1]$.
- **Bits `84..91` (8 bits) :** Contrôle d'intégrité **CRC-8** bit-à-bit de polynôme générateur $q(x) = x^8 + x^2 + x + 1$ (`crc8Poly = 0x07`) calculé sur les 84 premiers bits. Ce CRC-8 rejette quasi-certainement ($P_{\text{faux positif}} \le 2^{-8} \times 2^{-23} = 2^{-31}$ avec Magic+Version+Flags) tout bruit aléatoire qui décoderait accidentellement vers un mot de code BCH valide.
- **Bits `92..126` (35 bits) :** Parité systématique $\text{BCH}(127, 92, t=5)$.
- **Bit `127` (1 bit) :** Bit de parité paire globale : $b_{127} = \bigoplus_{i=0}^{126} b_i$.

**Vecteurs de test dorés vérifiés en CI** ([`codec_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/codec_test.go) & [`watermarkcodec/codec_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/watermarkcodec/codec_test.go)) :

| `watermark_id` (61-bit) | Trame Hexadécimale 16 Octets (BCH5 v2) |
| :--- | :--- |
| `1` | `4e57200000000000000013d89a6c3ffb` |
| `42` | `4e572000000000000002aec74483c509` |
| `1024` | `4e57200000000000004006e88519f2a5` |
| `9876543210123456` | `4e572002316a9e9a5f0c00d4312951ed` |
| `2305843009213693951` ($2^{61} - 1$) | `4e5721fffffffffffffffe0694a2eb3a` |

### 8.3 Décodage Algébrique : Syndromes, Berlekamp-Massey & Recherche de Chien

À la réception d'un vecteur bruité $R(x) = C(x) + E(x)$ de $127$ bits, [`bchDecode`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/bch5.go#L222-L328) exécute quatre étapes algébriques exactes :

1. **Calcul des $2t = 10$ syndromes dans $GF(2^7)$ :**
   $$
   S_j = R(\alpha^j) = \bigoplus_{\substack{i=0 \\ R_i = 1}}^{126} \alpha^{\big((126 - i)\cdot j\big) \bmod 127}, \qquad j \in \{1, 2, \dots, 10\}
   $$
   Si $S_1 = S_2 = \dots = S_{10} = 0$, aucune erreur n'est détectée ($0$ bit corrigé).

2. **Algorithme de Berlekamp-Massey (synthèse du polynôme localisateur d'erreurs $\Lambda(x)$) :**
   Itère pour $n = 1 \dots 10$ afin de trouver le registre LFSR minimal $C(x) = 1 + C_1 x + \dots + C_L x^L$ générant la suite des syndromes, en calculant la discrépance à l'étape $n$ :
   $$
   d_n = S_n \oplus \bigoplus_{i=1}^{L} C_i \otimes S_{n-i}
   $$
   Si $d_n \neq 0$, mise à jour $C(x) \leftarrow C(x) \oplus (d_n \otimes b^{-1}) \cdot x^m B(x)$ (avec échange si $2L \le n - 1$). Si le degré final $L > t = 5$, le mot contient plus de 5 erreurs et est rejeté.

3. **Recherche de Chien (*Chien Search*) :**
   Évalue $C(x)$ en tous les éléments $\alpha^{-p} = \alpha^{(127-p)\bmod 127}$ pour $p \in [0, 126]$ :
   $$
   C(\alpha^{-p}) = 0 \implies \text{bit erroné à l'indice } i = 126 - p
   $$
   On vérifie `len(errPositions) == L`, on inverse chaque bit identifié ($R_i \leftarrow R_i \oplus 1$), puis on **re-vérifie** que tous les syndromes $S_1 \dots S_{10}$ s'annulent.

4. **Validation Sémantique & CRC-8 ([`DecodeFrameBits`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/bch5.go#L136-L190)) :**
   Recalcule le CRC-8 sur les bits `0..83` corrigés et vérifie l'égalité stricte avec les bits `84..91`, puis valide `Magic == 0x4E57`, `Version == 2`, `Flags == 0` et $1 \le \text{watermark\_id} \le 2^{61}-1$.

### 8.4 Stéganographie Fréquentielle Koch-Zhao dans le Domaine DCT-2D 8×8

L'injection dans les pixels s'effectue via [`EmbedWatermarkID`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/dct.go#L42-L79) sur des blocs disjoints de $8 \times 8$ pixels dans le canal de luminance $Y$ (coefficients de chrominance préservés).

1. **Conversion Luminance ITU-R BT.601 :**
   Pour chaque bloc $8 \times 8$ débutant en $(x_0, y_0)$ et pour $x, y \in \{0, \dots, 7\}$ :
   $$
   f(x, y) = 0{,}299 \cdot R(x_0+x, y_0+y) + 0{,}587 \cdot G(x_0+x, y_0+y) + 0{,}114 \cdot B(x_0+x, y_0+y)
   $$

2. **Transformée en Cosinus Discrète 2D ($\text{DCT-2D}$) :**
   $$
   F(u, v) = \frac{1}{4}\,\alpha(u)\,\alpha(v) \sum_{x=0}^{7} \sum_{y=0}^{7} f(x, y) \cos\!\left(\frac{(2x+1)u\pi}{16}\right) \cos\!\left(\frac{(2y+1)v\pi}{16}\right)
   $$
   avec le facteur d'orthonormalité $\alpha(k) = \frac{1}{\sqrt{2}}$ si $k = 0$, sinon $1$ (précalculé dans `cosTable[8][8]` et `alphaTable[8]` dans [`dct.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/dct.go#L26-L37)).

3. **Modulation Différentielle Koch-Zhao aux Fréquences Médianes $(4,5)$ vs $(5,4)$ :**
   Les basses fréquences (coin haut-gauche) porteraient une distorsion visuelle trop forte ; les hautes fréquences (coin bas-droite) sont détruites par la quantification AVIF (`Quality = 65`). Le codec cible donc la paire symétrique médiane $(u_1, v_1) = (4, 5)$ et $(u_2, v_2) = (5, 4)$ avec une marge de décision $m = \text{dctMargin} = 12{,}0$ et un saut d'injection $\Delta = \text{dctDelta} = 18{,}0$ ([`injectBitInBlock`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/dct.go#L153-L186)) :
   $$
   \begin{cases}
   \text{Si } b = 1 \text{ et } F(4,5) \le F(5,4) + 12{,}0 : & F'(4,5) = F(5,4) + 18{,}0 \\
   \text{Si } b = 0 \text{ et } F(5,4) \le F(4,5) + 12{,}0 : & F'(5,4) = F(4,5) + 18{,}0
   \end{cases}
   $$
   *(Hystérésis asymétrique : si la relation d'ordre est déjà satisfaite avec une marge $> 12{,}0$, le bloc n'est pas modifié du tout — zéro dégradation inutile sur les zones texturées !)*

4. **Transformée Inverse ($\text{IDCT-2D}$) & Préservation Chromatique :**
   $$
   f'(x, y) = \frac{1}{4} \sum_{u=0}^{7} \sum_{v=0}^{7} \alpha(u)\,\alpha(v)\,F'(u, v) \cos\!\left(\frac{(2x+1)u\pi}{16}\right) \cos\!\left(\frac{(2y+1)v\pi}{16}\right)
   $$
   En appliquant le même décalage scalaire $\delta(x, y) = f'(x, y) - f(x, y)$ aux trois canaux $R, G, B$ (avec *clamping* dans $[0, 255]$ via `clampUint8`), la teinte et la chrominance relatives sont préservées et $\Delta Y = 0{,}299\delta + 0{,}587\delta + 0{,}114\delta = 1{,}000 \cdot \delta$.

### 8.5 Vote Souple Multi-Tuiles, Budget Spatial & Équation d'Exhaustion 61-bit

- **Capacité spatiale & Tuilage redondant :**
  Pour une image de dimensions $W \times H$, le nombre de blocs $8 \times 8$ utilisables est :
  $$
  N_{\text{blocs}} = \left\lfloor \frac{W}{8} \right\rfloor \times \left\lfloor \frac{H}{8} \right\rfloor
  $$
  Une trame complète consomme $128$ blocs (dimension minimale théorique ex. $128 \times 64$ ou $96 \times 96$ pixels $\implies 144$ blocs). L'image embarque :
  $$
  T = \min\!\left(16,\; \left\lfloor \frac{N_{\text{blocs}}}{128} \right\rfloor\right) \text{ tuiles complètes de 128 bits}
  $$
  Sur une image Full HD $1920 \times 1080$ ($32\,400$ blocs), les 16 tuiles saturées n'affectent que $16 \times 128 = 2\,048$ blocs (soit seulement **$6{,}3\%$** de la surface de l'image).

- **Extraction par Vote Souple (*Soft-Margin Combining*) + Fallback par Tuile ([`ExtractWatermarkID`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/dct.go#L83-L141)) :**
  Pour chaque bloc $k$ appartenant à la tuile $\tau \in [0, T-1]$ à la position de bit $p = k \bmod 128$, le détecteur mesure la différence signée continue :
  $$
  \Delta_k = \hat{F}_k(4, 5) - \hat{F}_k(5, 4)
  $$
  1. **Passe 1 (Vote Souple Agrégé) :** Calcule le score cumulé $S_{\text{soft}}(p) = \sum_{\tau=0}^{T-1} \Delta_{\tau \cdot 128 + p}$, décide $\hat{b}_p = \mathbb{1}[S_{\text{soft}}(p) > 0]$, puis décode par BCH5 + CRC-8. *(Les blocs à forte marge écrasent les blocs bruités par la quantification AVIF).*
  2. **Passe 2 (Fallback Tuile par Tuile) :** En cas de recadrage partiel ou d'occlusion détruisant certaines tuiles, tente indépendamment `DecodeFrameBits(tileBits[t])` pour $t = 0 \dots T-1$.

- **Capacité de l'espace 61-bit :**
  $$
  N_{\max} = 2^{61} - 1 = 2\,305\,843\,009\,213\,693\,951 \approx 2{,}305 \times 10^{18} \text{ livraisons canoniques uniques}
  $$
  Même à un rythme soutenu de $100\,000$ nouvelles livraisons uniques par seconde, l'espace 61-bit mettrait plus de **$730\,000$ ans** à s'épuiser (et en cas d'overflow, `func_allocate_watermark_id_lease` lève une exception qui fait échouer la requête en `503` fail-closed).

---

## 9. Service Serverless Isolé (`serverless/watermark`), HiLo & Ingestion Locale (`:8081`)

### 9.1 Isolation Stricte du Module Go & Exécution Zero-Disk

Le microservice [`serverless/watermark/`](https://github.com/QuentinRegnier/nubo-backend/tree/main/serverless/watermark) possède son propre [`go.mod`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/go.mod) et son propre [`Dockerfile`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/Dockerfile) (`USER 10001:10001`). Le test AST [`isolation_guard_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/isolation_guard_test.go) prouve en CI qu'il a **zéro import** depuis `server/` et **zéro** directive `replace`. Toute sa configuration ([`config.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/config/config.go)) exclut toute base de données.

### 9.2 Pipeline HTTP `GET /process` : Vérification, MinIO S3 & AVIF en RAM

La méthode [`handleProcess`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/cmd/watermark/main.go#L207-L331) exécute le flux suivant de manière 100 % stateless et Zero-Disk :

1. **Headers de sécurité systématiques (succès comme erreur) :**
   `Cache-Control: private, no-store`, `Pragma: no-cache`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`, `Vary: Authorization`.
2. **Vérification de la capacité ([`Verifier.Verify`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/capability.go#L120-L306)) :**
   - Méthode HTTP != `GET` → `405 Method Not Allowed`.
   - Jeton manquant / malformé / signature Ed25519 invalide → `401 Unauthorized`.
   - Longueur $> 4096$, `v != 1`, `aud != "numan-watermark"`, `m != "GET"`, `TTL > maxTTLSec`, `iat > now + clockSkew` (`60 s`), traversal (`..`, `\`, `://`, `?`, `#`), identifiants invalides → `403 Forbidden`.
   - `now > exp` → `410 Gone` (le client sait qu'il doit rappeler `POST /media/sign`).
   *(Jamais de `502` pour un refus d'autorisation, et jamais de log de `cap`, `ok`, `aid` ou `rid`).*
3. **Résolution canonique du `watermark_id` 61-bit (cf. § 9.3 & 9.4) :**
   Si `claims.WatermarkID > 0`, il est utilisé directement ; sinon, appel à `coordinator.ResolveCanonicalWatermarkID(...)`. **En cas d'erreur, fail-closed `503 Service Unavailable`** : aucune image n'est jamais rendue sans enregistrement durable confirmé.
4. **Lecture S3 Read-Only en RAM ([`MinioReader.GetObject`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/storage/minio.go#L68-L112)) :**
   - Lit `claims.ObjectKey` dans `MINIO_BUCKET_NAME` avec `io.LimitReader(obj, maxBytes+1)` (`25 MiB` max par défaut).
   - Note subtile sur `ObjectETag` : dans [`main.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/cmd/watermark/main.go#L262-L265), si `RequireStrictETag == false` et que `claims.ObjectETag` ne commence pas par `'e'` (c'est-à-dire le format logique `"v1:<updated_at>"` généré par `deriveMediaVersionOrETag`), la comparaison d'ETag S3 littéral est ignorée tout en conservant `claims.ObjectETag` comme version canonique dans PostgreSQL ; si `ObjectETag` commence par `"etag:"`, `MinioReader` vérifie l'ETag S3 exact (`410 Gone` si mismatch).
5. **Décodage, Tatouage & Ré-encodage AVIF en RAM ([`avif.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/image/avif.go)) :**
   - `DecodeAVIF` valide le header et plafonne à `16384 × 16384` et `64 000 000` pixels (~256 MiB RGBA max).
   - `codec.EmbedWatermarkID(srcImg, canonicalID)` injecte la trame BCH5 via Koch-Zhao.
   - `EncodeAVIF` compresse en RAM (`Quality = 65`, `Speed = 5`).
6. **Réponse HTTP `200 OK` (`Content-Type: image/avif`) + Télémétrie asynchrone non bloquante.**

### 9.3 Allocateur HiLo 61-bit PostgreSQL, Préfetch & Single-Flight `DeliveryScope`

Dans [`serverless/watermark/internal/workerclient/hilo.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/workerclient/hilo.go), le `Coordinator` gère localement l'allocation de candidats IDs 61-bit :

- **Bail actif & Préfetch Proactif ([`NextCandidateID`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/workerclient/hilo.go#L150-L202)) :** Chaque pod watermark réserve des blocs contigus de `LeaseBlockSize = 1000` IDs (`TTL = 3600 s`) via `POST /internal/watermark/v1/id-leases`. Dès que le bail actif descend à $\le 20\%$ restant (`LeaseRefillRatio = 0.20`) ou à $\le 60\text{ s}$ de son expiration (`minPrefetchHorizon`), une goroutine préfetch un bail `standby` en arrière-plan pour éviter toute latence sur le chemin critique. Les baux consommés ou expirés ne sont **jamais** réémis.
- **Cache canonique borné (TTL `5 min`, max `50 000` entrées) :** Ne stocke **exclusivement** que des `watermark_id` déjà confirmés par PostgreSQL (jamais de candidat non résolu).
- **Single-Flight par `DeliveryScope` ([`ResolveCanonicalWatermarkID`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/workerclient/hilo.go#L274-L345)) :** Si $K$ requêtes concurrentes arrivent sur le même pod pour le même tuple `(MediaID, MediaVersionOrETag, RecipientID, ContextType, ContextID)` (ex. chargement simultané ou retry réseau), une seule appelle `NextCandidateID` et `POST /resolve` ; les $K-1$ autres attendent `<-call.done` et partagent le même `watermark_id` canonique sans gaspiller d'IDs HiLo.

### 9.4 Séparation Critique vs Non-Critique : Transaction SQL vs QueueDB Write-Behind

Les tables et procédures stockées PostgreSQL L3 se trouvent dans [`server/schema.sql`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L3899-L4168) et la migration additive [`20261204_watermark_deliveries_and_hilo.sql`](https://github.com/QuentinRegnier/nubo-backend/blob/main/docs/migrations/20261204_watermark_deliveries_and_hilo.sql) :

| Opération | Chemin | Stockage & Procédure SQL | Garantie Architecturale |
| :--- | :--- | :--- | :--- |
| **1. Allocation de bail HiLo** (`POST /id-leases`) | **Synchrone Critique** | Table `content.watermark_id_allocator` (`SELECT ... FOR UPDATE`) + journal immuable `content.watermark_id_leases` via [`content.func_allocate_watermark_id_lease`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L3957-L4022) + cache d'idempotence Redis 10 min par `request_id` ([`func_watermark_ingest.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/redis/func_watermark_ingest.go#L53-L91)) | Aucun chevauchement d'intervalles possible entre réplicas ou datacenters ; un retry réseau ne gaspille pas un second bloc. |
| **2. Résolution canonique** (`POST /resolve`) | **Synchrone Critique** | Table `content.watermark_deliveries` + contrainte `UNIQUE (media_id, media_version_or_etag, recipient_id, context_type, context_id)` via [`content.func_resolve_watermark_delivery`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L4028-L4088) (`INSERT ... ON CONFLICT DO UPDATE ... RETURNING watermark_id, (xmax = 0) AS created_new`) | Deux pods concurrents en course pour le même `DeliveryScope` sont sérialisés par l'index unique PostgreSQL et obtiennent **exactement le même** `watermark_id` avant le rendu AVIF. |
| **3. Télémétrie post-rendu** (`POST /render-events`) | **Asynchrone Non-Critique** | `asyncCh` (capacité `2048`) → `POST /render-events` → déduplication Redis `SET NX EX` 10 min (`request_id`) → `redis.EnqueueDB(..., EntityWatermarkDelivery, ActionUpdate, ..., TargetPostgres)` → Worker batch [`handleWatermarkDeliveryRenderUpdates`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/postgres_batch.go#L536-L580) → [`content.func_record_watermark_render_event`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L4131-L4168) | Met à jour `rendered_at` (`COALESCE`), `status` (`2=rendered`, `3=failed`, jamais rétrogradé de `2` à `3`), `render_count + 1`, `last_render_duration_ms` et `last_error_code` sans ajouter 1 ms à la livraison de l'image, avec dichotomie DLQ (`postgres_errors`) et exclusion totale de MongoDB L2 ([`mongo_batch.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/mongo_batch.go#L102-L104)). |

### 9.5 Protocole Authentifié `worker-ingest` (`:8081`), Localité DC & Anti-Rejeu

Le serveur interne [`server/internal/api/worker_ingest/server.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/worker_ingest/server.go) démarre **exclusivement** dans [`server/cmd/api/main.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/cmd/api/main.go#L408-L431) lorsque `role.RunsWriteBehind() == true` (`monolith` ou `worker_node`). Il n'est **jamais** exposé par Traefik Ingress.

Chaque requête `POST` envoyée par [`workerclient.HTTPClient`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/workerclient/client.go#L195-L238) est soumise à 7 vérifications séquentielles dans `authenticatedPOST` :

1. **Limite de corps stricte :** `64 KiB` (`http.MaxBytesReader`) + `json.NewDecoder(...).DisallowUnknownFields()`.
2. **Présence des 6 headers obligatoires :** `X-Numan-Key-Id`, `X-Numan-Timestamp`, `X-Numan-Nonce` (16..128 car.), `X-Numan-Body-SHA256`, `X-Numan-Datacenter`, `X-Numan-Signature`.
3. **Localité Datacenter stricte :** `X-Numan-Datacenter == localDatacenter` (sinon `403 DATACENTER_MISMATCH`), revérifiée dans le payload JSON par [`watermark_ingest_service.Service`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/watermark_ingest_service/ingest_service.go#L231-L241).
4. **Fenêtre temporelle ($\pm 60\text{ s}$) :** Rejet `401` si $|t_{\text{now}} - t_{\text{req}}| > 60\text{ s}$.
5. **Intégrité du corps en temps constant :** `subtle.ConstantTimeCompare(sha256(body), X-Numan-Body-SHA256)`.
6. **Signature HMAC-SHA256 en temps constant :** Vérifie `hmac.Equal` avec la clé `kid` dédiée sur la chaîne canonique :
   ```text
   v1\n<METHOD>\n<PATH>\n<TIMESTAMP>\n<NONCE>\n<DATACENTER>\n<BODY_SHA256>
   ```
7. **Protection anti-rejeu Redis (`SET NX EX`) :** [`ClaimWatermarkIngestNonce`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/redis/func_watermark_ingest.go#L25-L49) pose la clé `watermark:ingest:nonce:<dc>:<nonce>` sur `RdbCore` avec TTL `2 min`. **Si Redis est injoignable, échoue fermé (`503`)** (ne désactive jamais l'anti-rejeu).

---

## 10. Investigation Forensique & Rétrocompatibilité (`cmd/admin`)

Lorsqu'une image fuitée est retrouvée, l'outil CLI [`server/cmd/admin/main.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/cmd/admin/main.go) appelle [`ExtractAndResolveForensicData`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/admin/service/forensic_service.go#L59-L110) :

1. **Décodage universel en RAM :** Tente `avif.Decode`, puis fallback `image.Decode` (JPEG, PNG) — ce qui permet d'analyser aussi bien un `.avif` original qu'une capture ré-encodée en PNG/JPEG.
2. **Extraction v2 prioritaire (`watermarkcodec.ExtractWatermarkID`) :** Effectue le vote souple DCT sur les 16 tuiles, décode le mot $\text{BCH}(127, 92, t=5)$, vérifie le CRC-8, et retourne le `watermark_id` 61-bit + le nombre de bits corrigés (`CorrectedBits`).
3. **Enrichissement PostgreSQL (si `DB_DSN` fourni) :** Appelle [`FuncGetWatermarkDeliveryByID`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_get_watermark_delivery.go) → [`content.func_get_watermark_delivery_by_id($1)`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql#L4091-L4128) pour récupérer `MediaID`, `MediaVersionOrETag`, `AuthorID`, `RecipientID` (**Coupable**), `ContextType`, `ContextID`, `DatacenterID`, `IssuedAt` et `RenderedAt`.
4. **Fallback v1 legacy :** Si aucun tatouage v2 n'est détecté, bascule automatiquement sur [`extractLegacyBitsFromDCT`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/admin/service/forensic_service.go#L128-L142) et le parseur `A:<author>|P:<post>|R:<reader>|T:<ts>` pour garantir la traçabilité des médias archivés avant migration.

---

## 11. Infrastructure Kubernetes, Sécurité Réseau & Observabilité Prometheus

1. **Workload & Durcissement ([`k8s/05-apps/watermark.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/05-apps/watermark.yaml)) :**
   - `runAsNonRoot: true`, `runAsUser: 10001`, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `capabilities: {drop: ["ALL"]}`, `automountServiceAccountToken: false`.
   - `ConfigMap/numan-watermark-config` ([`k8s/01-config/configmaps.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/01-config/configmaps.yaml#L110-L135)) pointe `WORKER_INGEST_URL` vers le Service local datacenter `http://worker-ingest-${DC_ID}:8081` ([`k8s/05-apps/worker.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/05-apps/worker.yaml#L35-L72)).
   - `PodDisruptionBudget` (`minAvailable: 1`) + `topologySpreadConstraints` + HPA ([`k8s/07-autoscaling/hpa.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/07-autoscaling/hpa.yaml)).
2. **Ingress Traefik & Confidentialité ([`k8s/06-ingress/ingress.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/06-ingress/ingress.yaml#L57-L80), [`middleware.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/06-ingress/middleware.yaml#L102-L115), [`traefik-helmchartconfig.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/06-ingress/optional/traefik-helmchartconfig.yaml#L58-L68)) :**
   - Route `numan-https-watermark` expose uniquement `/process` → `Service/watermark:8080` avec les middlewares `hsts`, `limit-body-20m`, `watermark-headers` (`Cache-Control: private, no-store`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`).
   - Traefik supprime `RequestPath` des access logs (`RequestPath: drop`) afin qu'aucune query string `?cap=<opaque>` ne soit jamais persistée sur disque.
3. **Isolation Réseau (`NetworkPolicy`, [`k8s/02-security/networkpolicies.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/02-security/networkpolicies.yaml#L56-L112)) :**
   - Ingress `:8080` autorisé uniquement depuis `traefik` (`kube-system`).
   - Egress `:8081` et Ingress `:8081` restreints aux pods partageant exactement le même label `numan.io/datacenter: "${DC_ID}"` (`app.kubernetes.io/name: watermark` → `numan.io/worker-ingest-capable: "true"`).
4. **IAM MinIO Read-Only ([`k8s/04-storage/bucket-init-jobs.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/04-storage/bucket-init-jobs.yaml#L100-L108)) :**
   - Politique `numan-hot-watermark-ro` limitant l'utilisateur S3 dédié à `Action: ["s3:GetObject"]` sur `arn:aws:s3:::$BUCKET/*` uniquement.
5. **Métriques Prometheus (`:9090/metrics`, [`observability.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/observability/observability.go)) :**
   - `numan_watermark_http_requests_total{datacenter,route,status}`
   - `numan_watermark_auth_failures_total{datacenter,reason}`
   - `numan_watermark_worker_errors_total{datacenter,op}`
   - `numan_watermark_render_duration_ms_sum`, `numan_watermark_render_total`, `numan_watermark_in_flight_requests`
   - `numan_watermark_hilo_leases_allocated_total`, `numan_watermark_hilo_lease_remaining`
   - `numan_watermark_canonical_cache_hits_total`, `numan_watermark_canonical_cache_misses_total`
   - `numan_watermark_async_events_dropped_total`

---

## 12. Stratégie de Tests Automatisés & Validation Cross-Module

Le système est couvert par des suites unitaires et de contrat dans **les deux modules Go** (exécutables indépendamment avec `GOWORK=off`) :

| Couche | Fichiers de Test | Ce qui est vérifié |
| :--- | :--- | :--- |
| **Isolation Module Serverless** | [`isolation_guard_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/isolation_guard_test.go) | Analyse AST garantissant zéro import depuis `server/` et zéro `replace` dans `go.mod`. |
| **Capacité Ed25519 / HMAC** | [`capability_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/capability_test.go), [`watermark_capability_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/security/watermark_capability_test.go), [`watermark_url_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/watermark_url_test.go) | Signatures Ed25519, rotation multi-`kid`, rejet expiration (`410`), traversal (`403`), clé absente fail-closed (`503`). |
| **Codec BCH5 & DCT AVIF** | [`codec_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/codec_test.go), [`watermarkcodec/codec_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/watermarkcodec/codec_test.go) | 5 vecteurs dorés cross-module, correction de 5 bits erronés par Berlekamp-Massey, roundtrip AVIF complet. |
| **HiLo, Single-Flight & HTTP** | [`workerclient_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/workerclient/workerclient_test.go), [`main_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/cmd/watermark/main_test.go), [`config_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/config/config_test.go) | Préfetch bail à $\le 20\%$, single-flight sous concurrence, fail-closed `503` si `worker-ingest` indisponible, flux complet `/process`. |
| **`media_service` & Cascade** | [`media_service_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/media_service_test.go), [`media_validation_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/media_validation_test.go), [`sign_media_io_models_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/media_models/sign_media_io_models_test.go), [`object_cache_media_service_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/cache_service/object_cache_service/object_cache_media_service_test.go) | Contrôle d'accès quarantaine/rejet, anti-usurpation `PostID`, cascade L1→L2→L3 sans double-wrapping d'erreurs. |
| **Worker Ingest, SQL & Batch** | [`server_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/worker_ingest/server_test.go), [`ingest_service_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/watermark_ingest_service/ingest_service_test.go), [`func_watermark_deliveries_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_watermark_deliveries_test.go), [`watermark_delivery_worker_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/watermark_delivery_worker_test.go) | Anti-rejeu nonce, `DATACENTER_MISMATCH`, idempotence bail HiLo, contrats `Scan()` SQL, flush Write-Behind `EntityWatermarkDelivery`. |
| **Forensique Admin** | [`forensic_service_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/admin/service/forensic_service_test.go), [`cmd/admin/main_test.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/cmd/admin/main_test.go) | Extraction v2 BCH5 + résolution SQL + fallback v1 legacy. |

Commandes de validation :

```bash
# Module standalone watermark (aucune dépendance vers server/)
cd serverless/watermark && GOWORK=off go test -v -race ./...

# Backend principal : media, sécurité, worker-ingest, postgres, forensic
cd server && GOWORK=off go test -v -race \
  ./internal/service/media_service/... \
  ./internal/pkg/security/... \
  ./internal/pkg/watermarkcodec/... \
  ./internal/api/worker_ingest/... \
  ./internal/service/watermark_ingest_service/... \
  ./internal/repository/postgres/... \
  ./admin/service/... \
  ./cmd/admin/...
```

---

## 13. Cartographie Complète du Code (Liens GitHub Directs)

### Backend API, `media_service`, Sécurité & Modèles (`server/`)

| Fichier | Rôle |
| :--- | :--- |
| [`server/internal/service/media_service/helpers.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/helpers.go) | Cascade L1→L2→L3 (`getMediaCascade`), `FormatMediaViewsCascade` (`MGET`), `GenerateMediaViewCascade`, `generateWatermarkedURL`, `deriveMediaVersionOrETag`. |
| [`server/internal/service/media_service/get_signed_url_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/get_signed_url_service.go) | Contrôle d'accès Zero-Trust contextuel (`Post`, `Conversation`, `Avatar`), anti-usurpation et bouclier quarantaine/rejet. |
| [`server/internal/service/media_service/upload_media_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/upload_media_service.go) | Validation pixels, resize Lanczos, encodage AVIF, upload MinIO, provisionnement L1 + `EnqueueDB` + rollback S3. |
| [`server/internal/service/media_service/activate_media_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/media_service/activate_media_service.go) | Activation out-of-band (`ActivateMediaBatch`, `ActivateMediaForMessage`) et désactivation (`DeactivateMediaBatch`). |
| [`server/internal/api/handlers/media_handlers/sign_media_handler.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/handlers/media_handlers/sign_media_handler.go) | Handler HTTP `POST /media/sign`. |
| [`server/internal/api/handlers/media_handlers/upload_media_handler.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/handlers/media_handlers/upload_media_handler.go) | Handler HTTP `POST /media/upload` + détection quarantaine `TrustScore`. |
| [`server/internal/pkg/security/watermark_capability.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/security/watermark_capability.go) | Émission et signature Ed25519 (ou fallback HMAC) du jeton `?cap=<opaque>`. |
| [`server/internal/domain/models/media_models/mediaPayload.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/media_models/mediaPayload.go) | Modèle métier `MediaPayload` et `Validate()`. |
| [`server/internal/domain/models/media_models/sign_media_io_models.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/media_models/sign_media_io_models.go) | Contrats `SignMediaInput` (anti-ambiguïté) et `SignMediaOutput`. |
| [`server/internal/domain/models/media_models/media_view.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/media_models/media_view.go) | DTO `MediaView` (`media_id` + `url`) retourné par les flux Posts/Messages/Profils. |
| [`server/internal/domain/models/watermark_models/watermark_models.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/domain/models/watermark_models/watermark_models.go) | Modèles et validations `AllocateLeaseInput`, `ResolveDeliveryInput`, `RenderEventInput`, `WatermarkDeliveryRecord`. |
| [`server/internal/variables/media_constants.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/variables/media_constants.go) | Constantes de visibilité (`-3` à `2`) et encodage AVIF (`Quality=65`, `Speed=5`, `MaxWidth=1920`). |
| [`server/internal/service/security_service/left_post_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/security_service/left_post_service.go) | Vérification d'accès et récupération cascade L1→L2→L3 des posts. |
| [`server/internal/service/security_service/left_member_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/security_service/left_member_service.go) | Vérification d'appartenance et rôle d'un membre dans une conversation. |

### Couche Données L1/L2/L3, Worker Ingest & Batch (`server/`)

| Fichier | Rôle |
| :--- | :--- |
| [`server/schema.sql`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/schema.sql) | Tables `content.media`, `content.watermark_id_allocator`, `content.watermark_id_leases`, `content.watermark_deliveries` et fonctions SQL `content.get_media`, `func_allocate_watermark_id_lease`, `func_resolve_watermark_delivery`, `func_get_watermark_delivery_by_id`, `func_record_watermark_render_event`. |
| [`docs/migrations/20261204_watermark_deliveries_and_hilo.sql`](https://github.com/QuentinRegnier/nubo-backend/blob/main/docs/migrations/20261204_watermark_deliveries_and_hilo.sql) | Migration SQL idempotente additive sans verrouillage pour déployer les tables/fonctions watermark v2. |
| [`server/internal/service/cache_service/object_cache_service/object_cache_media_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/cache_service/object_cache_service/object_cache_media_service.go) | Cache L1 `redis.Media` (`Tier 2 Object Pool`) en MsgPack. |
| [`server/internal/repository/mongo/func_get_media_by_id.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/mongo/func_get_media_by_id.go) | Lecture L2 MongoDB Warm Storage d'un média. |
| [`server/internal/repository/postgres/func_get_media.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_get_media.go) | Lecture L3 PostgreSQL (`content.get_media`) et mapping des rejets `-1`/`-2`. |
| [`server/internal/repository/postgres/func_allocate_watermark_id_lease.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_allocate_watermark_id_lease.go) | Appel transactionnel à `content.func_allocate_watermark_id_lease` sur le Primary Writer. |
| [`server/internal/repository/postgres/func_resolve_watermark_delivery.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_resolve_watermark_delivery.go) | Appel atomique à `content.func_resolve_watermark_delivery` sur le Primary Writer. |
| [`server/internal/repository/postgres/func_record_watermark_render_event.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_record_watermark_render_event.go) | Mise à jour idempotente de télémétrie post-rendu (`func_record_watermark_render_event`). |
| [`server/internal/repository/postgres/func_get_watermark_delivery.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/postgres/func_get_watermark_delivery.go) | Lecture forensique d'une livraison par son `watermark_id` 61-bit. |
| [`server/internal/repository/redis/func_watermark_ingest.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/repository/redis/func_watermark_ingest.go) | Anti-rejeu `SET NX EX` des nonces `:8081`, cache d'idempotence de baux HiLo et déduplication `render-events`. |
| [`server/internal/api/worker_ingest/server.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/api/worker_ingest/server.go) | Serveur HTTP interne `:8081` (auth HMAC + SHA-256 + Nonce + DC locality, `64 KiB` max). |
| [`server/internal/service/watermark_ingest_service/ingest_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/service/watermark_ingest_service/ingest_service.go) | Orchestration métier `:8081` : chemin critique SQL vs chemin asynchrone Redis `EnqueueDB`. |
| [`server/internal/worker/postgres_batch.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/postgres_batch.go) | `handleWatermarkDeliveryRenderUpdates` (flush batch + dichotomie DLQ) & marquage `-3` S3 2-phase. |
| [`server/internal/worker/mappers.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/worker/mappers.go) | `mediaMapper` (`content.media` pour `COPY IN` et `UPDATE FROM`). |

### Microservice Serverless Isolé (`serverless/watermark/`) & Forensique (`server/admin/`)

| Fichier | Rôle |
| :--- | :--- |
| [`serverless/watermark/cmd/watermark/main.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/cmd/watermark/main.go) | Serveur HTTP `:8080` (`/healthz`, `/readyz`, `/process`), `:9090/metrics`, pipeline Zero-Disk complet. |
| [`serverless/watermark/internal/auth/capability.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/auth/capability.go) | Vérificateur Ed25519 / HMAC-SHA256 des jetons `?cap=...`, validation stricte des claims et anti-traversal. |
| [`serverless/watermark/internal/codec/bch5.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/bch5.go) | Encodeur/décodeur $\text{BCH}(127, 92, t=5)$ sur $GF(2^7)$, CRC-8 (`0x07`), Berlekamp-Massey & Chien search. |
| [`serverless/watermark/internal/codec/dct.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/codec/dct.go) | Transformée DCT-2D / IDCT-2D $8 \times 8$, stéganographie Koch-Zhao $(4,5)$ vs $(5,4)$, tuilage 16x et vote souple. |
| [`serverless/watermark/internal/image/avif.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/image/avif.go) | Décodage/encodage AVIF en mémoire avec plafond `64 MP`. |
| [`serverless/watermark/internal/storage/minio.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/storage/minio.go) | Client MinIO Read-Only borné en RAM (`25 MiB`) avec vérification optionnelle `ETag`. |
| [`serverless/watermark/internal/workerclient/hilo.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/workerclient/hilo.go) | `Coordinator` : gestion des baux HiLo + préfetch, single-flight `DeliveryScope`, cache canonique 5 min, file async. |
| [`serverless/watermark/internal/workerclient/client.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/workerclient/client.go) | Client HTTP signé HMAC-SHA256 vers `worker-ingest-${DC_ID}:8081`. |
| [`serverless/watermark/internal/config/config.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/config/config.go) | Chargement & validation fail-closed de la configuration isolée. |
| [`serverless/watermark/internal/observability/observability.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/internal/observability/observability.go) | Logger JSON sans fuite de secrets + métriques Prometheus text-format. |
| [`serverless/watermark/Dockerfile`](https://github.com/QuentinRegnier/nubo-backend/blob/main/serverless/watermark/Dockerfile) | Image distroless/minimale non-root (UID `10001`). |
| [`server/internal/pkg/watermarkcodec/bch5.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/watermarkcodec/bch5.go) | Décodeur BCH5 miroir côté `server/` (zéro dépendance croisée avec `serverless/`). |
| [`server/internal/pkg/watermarkcodec/dct.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/internal/pkg/watermarkcodec/dct.go) | Extracteur DCT Koch-Zhao miroir côté `server/`. |
| [`server/admin/service/forensic_service.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/admin/service/forensic_service.go) | Pipeline forensique v2 BCH5 + enrichissement SQL + fallback v1 legacy. |
| [`server/cmd/admin/main.go`](https://github.com/QuentinRegnier/nubo-backend/blob/main/server/cmd/admin/main.go) | CLI d'investigation forensique (`go run ./cmd/admin <image.avif>`). |

### Kubernetes & Exploitation (`k8s/`)

| Fichier | Rôle |
| :--- | :--- |
| [`k8s/05-apps/watermark.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/05-apps/watermark.yaml) | Service, PDB, Deployment `watermark` durci (`readOnlyRootFilesystem`, UID `10001`). |
| [`k8s/05-apps/worker.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/05-apps/worker.yaml) | Services `worker-ingest` et `worker-ingest-${DC_ID}` sur port `8081`. |
| [`k8s/01-config/configmaps.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/01-config/configmaps.yaml) | `ConfigMap/numan-watermark-config` isolé. |
| [`k8s/01-config/secret-templates.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/01-config/secret-templates.yaml) | Séparation des secrets `signing`, `verify`, `ingest` et `minio-hot-watermark-ro`. |
| [`k8s/02-security/networkpolicies.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/02-security/networkpolicies.yaml) | `NetworkPolicy` TCP `8081` local-DC, `:8080` Traefik, `:9000` MinIO. |
| [`k8s/04-storage/bucket-init-jobs.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/04-storage/bucket-init-jobs.yaml) | Création de la policy IAM read-only `numan-hot-watermark-ro`. |
| [`k8s/06-ingress/ingress.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/06-ingress/ingress.yaml) | `Ingress/numan-https-watermark` routant `/process`. |
| [`k8s/06-ingress/middleware.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/06-ingress/middleware.yaml) | Middleware `watermark-headers` (`private, no-store`, `no-referrer`). |
| [`k8s/06-ingress/optional/traefik-helmchartconfig.yaml`](https://github.com/QuentinRegnier/nubo-backend/blob/main/k8s/06-ingress/optional/traefik-helmchartconfig.yaml) | Suppression de `RequestPath` des logs d'accès Traefik. |

---

## 14. Runbook Opérationnel : Rotation de Clés, Migration v1 → v2 & Diagnostic

### 14.1 Rotation de Clés Sans Coupure de Service (Zero-Downtime)

1. **Rotation des clés Ed25519 de Capacité (`?cap=...`) :**
   - Générer une nouvelle paire Ed25519 (`kid = wm-v2`).
   - Ajouter `wm-v2:<nouvelle-pub>` à `WATERMARK_CAPABILITY_PUBLIC_KEYS` tout en conservant `wm-v1:<ancienne-pub>`, puis effectuer un rollout de `Deployment/watermark`.
   - Mettre à jour `numan-watermark-signing-secrets` (`WATERMARK_CAPABILITY_ACTIVE_KEY_ID=wm-v2`, `WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY=<nouvelle-priv>`) et redémarrer `StatefulSet/api` et `StatefulSet/websocket`.
   - Après écoulement de `MaxCapabilityTTLSec` ($\le 1\text{ h}$), retirer `wm-v1` de `WATERMARK_CAPABILITY_PUBLIC_KEYS` et re-déployer `Deployment/watermark`.
2. **Rotation des secrets HMAC `worker-ingest` (`:8081`) :**
   - Ajouter `ingest-v2:<nouveau-secret>` dans `WATERMARK_WORKER_INGEST_KEYS` (en gardant `ingest-v1`) et déployer d'abord les pods `worker` / `monolith`.
   - Basculer `WATERMARK_WORKER_INGEST_KEY_ID=ingest-v2` sur `Deployment/watermark` et redéployer.
   - Purger `ingest-v1` de `WATERMARK_WORKER_INGEST_KEYS` et re-déployer les workers.
3. **Migration v1 → v2 :**
   - Appliquer [`docs/migrations/20261204_watermark_deliveries_and_hilo.sql`](https://github.com/QuentinRegnier/nubo-backend/blob/main/docs/migrations/20261204_watermark_deliveries_and_hilo.sql) sur PostgreSQL (additif, zéro verrou).
   - Provisionner les secrets Kubernetes, exécuter `job/minio-hot-init`, déployer `server/` (`:8081` actif), puis déployer `serverless/watermark`.

### 14.2 Matrice de Diagnostic Rapide

| Symptôme / Code HTTP | Cause Probable | Diagnostic & Remédiation |
| :--- | :--- | :--- |
| **`401 Unauthorized` sur `/process`** | `kid` inconnu lors d'une rotation, signature altérée ou `cap` tronqué. | Vérifier `numan_watermark_auth_failures_total{reason=...}` sur `:9090/metrics` et l'alignement `WATERMARK_CAPABILITY_ACTIVE_KEY_ID` ↔ `WATERMARK_CAPABILITY_PUBLIC_KEYS`. |
| **`403 Forbidden` sur `/media/sign` (`MEDIA_UNDER_REVIEW` / `MEDIA_REJECTED`)** | Média en quarantaine (`visibility = 2`) ou rejeté (`-2`), ou `media_id` absent de `post.MediaIDs` (anti-usurpation). | Vérifier `visibility` dans `content.media` ; valider que le client passe le bon `post_id` ou `conversation_id`. |
| **`410 Gone` sur `/process`** | Capacité expirée (`now > exp`, TTL `300 s`) ou `ETag` S3 modifié (`media_version_changed`). | Comportement nominal : le client doit rafraîchir l'URL via `POST /media/sign`. |
| **`503 Service Unavailable` sur `/process`** | `worker-ingest-${DC_ID}:8081` injoignable, PostgreSQL Primary indisponible, ou Redis Core tombé bloquant `SET NX EX` anti-rejeu. | Vérifier `kubectl -n numan get endpoints worker-ingest-${DC_ID}`, les `NetworkPolicy` `numan.io/datacenter`, et `numan_watermark_worker_errors_total` (le cache canonique 5 min continue de servir les scopes déjà résolus). |
| **`403 DATACENTER_MISMATCH` sur `:8081`** | Un pod `watermark` d'un datacenter tente d'appeler un `worker-ingest` d'un autre DC. | Vérifier `DATACENTER_ID` dans `numan-watermark-config` et `WORKER_INGEST_URL=http://worker-ingest-${DC_ID}:8081`. |
| **Investigation d'une image fuitée** | Besoin d'identifier `recipient_id` à partir d'un `.avif` / `.png` / `.jpg`. | Exécuter `cd server && DB_DSN="postgres://..." go run ./cmd/admin /chemin/image_fuitee.avif` (décode v2 BCH5 + enrichit depuis `content.watermark_deliveries`, ou bascule automatiquement en v1 legacy). |
