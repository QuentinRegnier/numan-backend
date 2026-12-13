# ADR-0006 — Articulation Filiation Visuelle, TrustMark / BCH-5, Niveau 5 Embeddings & Sauvegarde Indépendante

- **Statut** : Accepté (Architecture v1 + Feuille de route évaluée)
- **Date** : 2026-12-13
- **Périmètre** : `server/internal/service/vision_service/`, `serverless/vision/`, `serverless/watermark/`, `k8s/05-apps/vision.yaml`

---

## 1. Contexte & Distinction Juridique (Filiation Visuelle vs Attribution de Diffusion)

Le moteur de filiation visuelle (**SHA-256 + Meta PDQ + OpenCV ORB + RANSAC**) retrouve efficacement les copies et dérivés d'une image (y compris après compression, recadrage, rotation ou photographie d'écran) pour les besoins de modération et de réquisitions judiciaires (LCEN / DSA / PHAROS).

Toutefois :
- **La filiation visuelle prouve un lien entre deux fichiers** (image B dérivée de image A).
- **Elle ne prouve pas à elle seule qui a diffusé ou exfiltré l'image** : l'attribution repose sur le rapprochement avec :
  1. Les journaux techniques `compliance.lcen_activity_logs`,
  2. Les scellés judiciaires `moderation.legal_holds` (`MinioLegalVaultClient`),
  3. Le tatouage forensique invisible (`serverless/watermark/` + `content.watermark_deliveries`).

Pour cette raison, l'API admin sépare strictement :
1. **Découverte** : `POST /admin/media/visual-search` & `/expand`,
2. **Décision de modération humaine** : `POST /admin/media/visual-search/:search_id/moderate`,
3. **Conservation judiciaire scellée** : `POST /admin/media/visual-search/:search_id/preserve` (`minio-legal-vault` + `moderation.legal_holds` + `compliance.vault_access_audit`).

---

## 2. Évaluation complémentaire : TrustMark / BCH-5 en articulation avec `serverless/watermark/`

L'implémentation actuelle de `serverless/watermark/` utilise un tatouage **DCT AVIF** (cf. ADR-0004) très léger et sans disque, idéal pour la traçabilité des copies numériques classiques (réencodages, redimensionnements modérés).

Cependant, face aux **photographies d'écran** (moiré, perspective, recadrage sévère, flou optique) :
- Un tatouage DCT pur perd rapidement sa synchronisation spatiale.
- **TrustMark (Adobe/C2PA) combiné à un code correcteur BCH-5** (ou équivalent neuronal robuste aux distorsions géométriques) est recommandé en **évaluation complémentaire v2** dans `serverless/watermark/` pour :
  - Décoder un identifiant de livraison (`delivery_id`) même après capture photo d'écran,
  - Corréler directement une fuite retrouvée par `serverless/vision/` (ORB + RANSAC) avec l'utilisateur destinataire enregistré dans `content.watermark_deliveries`.
- **Critère d'adoption** : ne déployer TrustMark/BCH-5 qu'après validation sur le corpus `tests/vision_benchmark/corpus/05_screen_capture_and_photo/` (latence d'encodage acceptable sur le chemin critique média + taux de décodage > 85 % sans dégradation visuelle PSNR/SSIM).

---

## 3. Extensibilité Niveau 5 — Embeddings Sémantiques (DINOv2 / SigLIP + `pgvector`)

- **Hors scope v1** : les embeddings sémantiques ne sont **pas** activés en v1.
- L'interface `vision_service.SemanticEmbeddingProvider` et la colonne `content.media_visual_index.algo_version` préparent une activation ultérieure via ONNX Runtime + `pgvector` **uniquement si le benchmark (`tests/vision_benchmark/`) met en évidence un déficit de rappel** sur les dégradations extrêmes (`07_combined/`).
- **Règle d'or immuable** : un embedding sémantique ne doit **JAMAIS** conclure seul à une copie ; il ne peut que proposer des candidats soumis ensuite à RANSAC ou à la revue humaine (`review_required`).

---

## 4. Stockage OVHcloud Object Storage Multi-Zone & Sauvegarde Indépendante

OVHcloud Object Storage Multi-Zone assure la haute disponibilité face à la perte d'une zone de disponibilité, mais **ne remplace ni une sauvegarde indépendante, ni une réplication inter-région** (erreurs humaines, compromission de clés, corruption logique) :
1. **`minio-legal-vault` (`MinioLegalVaultClient`)** : activer Object Lock (WORM) + réplication asynchrone vers un bucket indépendant dans une seconde région souveraine UE avec clés distinctes.
2. **Index NVMe ORB/Faiss (`/var/lib/numan-vision`)** : considéré comme **cache reconstructible**. Les descripteurs `.orb` sont sauvegardés sur S3 (`VISION_S3_ORB_ARCHIVE_PREFIX=orb-archive/v1/`), et le job `media.rebuild_visual_index` garantit la reconstruction complète depuis les archives `.orb` ou les blobs originaux `blobs/v1/`.
