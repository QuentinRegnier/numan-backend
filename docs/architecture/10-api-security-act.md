# API SECURITY ACT — Architecture Complète de Sécurité Zero-Trust aux I/O (`numan-backend`)

> **Spécification Technique d'Architecture — Source de Vérité Codebase (`numan-backend`)**
> Document de référence exhaustif couvrant l'ensemble des mécanismes de sécurité aux entrées/sorties (I/O) de [`numan-backend`](https://github.com/QuentinRegnier/numan-backend) : chaîne de middlewares HTTP/WSS (`MaxBodySize`, `RateLimiter`, `CORSMiddleware`, `ClientMetaMiddleware`, `JWTMiddleware`, `HMACMiddleware`, `TrustScoreMiddleware`, `AdminGuard`), Ratchet HMAC rotatif, authentification multifacteur (Email OTP, TOTP, Passkeys WebAuthn/FIDO2), renouvellement de jetons (`/refresh/jwt`, `/refresh/master`), système complet **Hard Ban anti-réinscription (anti ban-evasion)**, attestation matérielle mobile & Web (Apple App Attest / DeviceCheck, Google Play Integrity, Cloudflare Turnstile), détection perceptuelle PDQ et quarantaine silencieuse.

---

## Table des Matières

- **PARTIE I — GENÈSE, PRINCIPES ZERO-TRUST ET ARBITRAGES ARCHITECTURAUX**
  - [1. Philosophie Zero-Trust aux I/O & Modèle de Menace](#1-philosophie-zero-trust-aux-io--modèle-de-menace)
  - [2. Séparation des Couches & Défense en Profondeur](#2-séparation-des-couches--défense-en-profondeur)
  - [3. Arbitrages Structurels Majeurs](#3-arbitrages-structurels-majeurs)
- **PARTIE II — SPÉCIFICATION TECHNIQUE, CRYPTOGRAPHIE, FLUX I/O ET EXPLOITATION**
  - [4. Pipeline Global des Middlewares I/O (`routes.go`)](#4-pipeline-global-des-middlewares-io-routesgo)
    - [4.1 Boucliers Périphériques : `MaxBodySize`, `RateLimiter`, `CORSMiddleware`, `ClientMetaMiddleware`](#41-boucliers-périphériques--maxbodysize-ratelimiter-corsmiddleware-clientmetamiddleware)
    - [4.2 Garde Réseau & Privilèges : `AdminGuard` (WireGuard) & `ModeratorGuard`](#42-garde-réseau--privilèges--adminguard-wireguard--moderatorguard)
  - [5. Authentification JWT & Ratchet HMAC Bidirectionnel](#5-authentification-jwt--ratchet-hmac-bidirectionnel)
    - [5.1 Contrat JWT (`JWTMiddleware` & `GenerateToken`)](#51-contrat-jwt-jwtmiddleware--generatetoken)
    - [5.2 Signature des Requêtes & Réponses (`HMACMiddleware`)](#52-signature-des-requêtes--réponses-hmacmiddleware)
    - [5.3 Rotation Cryptographique (Ratchet), Fenêtre de Tolérance & Tombstone L1](#53-rotation-cryptographique-ratchet-fenêtre-de-tolérance--tombstone-l1)
    - [5.4 Renouvellement `/refresh/jwt` & `/refresh/master` + Sécurité WebSocket (`/ws`)](#54-renouvellement-refreshjwt--refreshmaster--sécurité-websocket-ws)
  - [6. Authentification Multifacteur (2FA : Email OTP, TOTP & Passkeys WebAuthn)](#6-authentification-multifacteur-2fa--email-otp-totp--passkeys-webauthn)
  - [7. Système Complet Hard Ban Anti-Réinscription (Anti Ban-Evasion)](#7-système-complet-hard-ban-anti-réinscription-anti-ban-evasion)
    - [7.1 Normalisation Canonique, Emails Jetables & Hashage HMAC-SHA256 Cloisonné](#71-normalisation-canonique-emails-jetables--hashage-hmac-sha256-cloisonné)
    - [7.2 Cascade L1 Redis O(1) ↔ L3 PostgreSQL & Purge RGPD](#72-cascade-l1-redis-o1--l3-postgresql--purge-rgpd)
    - [7.3 Exécution Unifiée du Hard Ban (`EnforceAntiEvasionOnHardBan`)](#73-exécution-unifiée-du-hard-ban-enforceantievasiononhardban)
  - [8. Attestation Matérielle Mobile & Anti-Bot Web (`attestation_service`)](#8-attestation-matérielle-mobile--anti-bot-web-attestation_service)
    - [8.1 iOS : Apple App Attest & Apple DeviceCheck (2 bits persistants)](#81-ios--apple-app-attest--apple-devicecheck-2-bits-persistants)
    - [8.2 Android : Google Play Integrity API & `hardware_id_hash`](#82-android--google-play-integrity-api--hardware_id_hash)
    - [8.3 Web / Desktop / PWA : Cloudflare Turnstile & Contraintes Navigateur](#83-web--desktop--pwa--cloudflare-turnstile--contraintes-navigateur)
  - [9. Signaux Métier, TrustScore & Quarantaine Silencieuse](#9-signaux-métier-trustscore--quarantaine-silencieuse)
    - [9.1 `TrustScoreMiddleware` & Zone de Quarantaine (`< 0.40`)](#91-trustscoremiddleware--zone-de-quarantaine--040)
    - [9.2 Scoring Réseau & Comportemental à l'Inscription (`EvaluateSignupRisk`)](#92-scoring-réseau--comportemental-à-linscription-evaluatesignuprisk)
    - [9.3 Empreintes Visuelles PDQ (`media_visual_index`) & Blacklist de Certifications](#93-empreintes-visuelles-pdq-media_visual_index--blacklist-de-certifications)
  - [10. Paramètres Dynamiques Hot-Reload (`internal/variables`)](#10-paramètres-dynamiques-hot-reload-internalvariables)
  - [11. Cartographie Complète du Code (Liens GitHub Directs)](#11-cartographie-complète-du-code-liens-github-directs)

---

# PARTIE I — GENÈSE, PRINCIPES ZERO-TRUST ET ARBITRAGES ARCHITECTURAUX

## 1. Philosophie Zero-Trust aux I/O & Modèle de Menace

`numan-backend` est conçu comme un routeur temps réel L1/L2/L3 devant maintenir une latence API inférieure à $5\text{ ms}$ tout en protégeant les entrées/sorties (HTTP REST, WebSocket WSS, médias et administration) contre six classes de menaces :

1. **Épuisement mémoire/CPU (DoS applicatif) :** requêtes géantes (`MaxBodySize`) et rafales par IP ou utilisateur (`RateLimiter`).
2. **Usurpation de session, rejeu et altération en transit (MITM / Replay) :** vérifiés sur chaque requête sécurisée via JWT + timestamp borné + signature HMAC bidirectionnelle (requête entrante **et** réponse sortante) adossée à un Ratchet rotatif.
3. **Réinscription après Hard Ban (Ban Evasion) :** contournement par alias email (`+tag`, points Gmail), emails jetables, changement de compte sur le même appareil (`firebase_installation_id`, `hardware_id_hash`, bit Apple DeviceCheck), réutilisation d'une licence officielle (`AddCertification`), ou ré-upload de médias bannis (`pHash` PDQ).
4. **Automatisation de masse (Bots / Émulateurs) :** filtrée à l'inscription par attestation matérielle native (iOS App Attest / DeviceCheck, Android Play Integrity) et **Cloudflare Turnstile** côté Web/PWA.
5. **Fuites de données sensibles & erreurs internes :** encapsulation stricte dans `*numan_error.AppError` ([`app_error.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/domain/numan_error/app_error.go)), zéro fuite SQL/stacktrace vers le client, et redaction/corrélation `TraceID`/`UserID` via [`numan_log`](https://github.com/QuentinRegnier/numan-backend/tree/main/server/internal/domain/numan_log).
6. **Exposition des routes d'administration :** isolation réseau stricte par tunnel VPN WireGuard (`AdminGuard` renvoyant `404 Not Found` hors CIDR autorisé).

---

## 2. Séparation des Couches & Défense en Profondeur

```
Requête HTTP / WSS entrante
  │
  ├─► [Couche 1 : Périphérique] MaxBodySize (2 MiB JSON / 15 MiB Multipart) ──► 413 PAYLOAD_TOO_LARGE
  ├─► [Couche 2 : Anti-Flood]   RateLimiter Redis (50 req / 10s / IP) ─────────► 429 TOO_MANY_REQUESTS (-0.05 TrustScore)
  ├─► [Couche 3 : Transport]    CORSMiddleware + ClientMetaMiddleware (IP, Port, UA-Hash)
  │
  ├─► (Routes Publiques /signup, /login, /verify-2fa/*, /refresh/*)
  │     └─► Validation modèle (Validate()) + Blocage emails jetables
  │     └─► Blacklists L1/L3 (email_hash, phone_hash, firebase_installation_id, hardware_id_hash)
  │     └─► Attestation matérielle / anti-bot (App Attest + DeviceCheck / Play Integrity / Turnstile)
  │     └─► Scoring risque faible -> Quarantaine silencieuse (TrustScore = 0.10) + Alerte admin
  │
  └─► (Routes Sécurisées REST & /ws)
        ├─► [Couche 4 : Identité]    JWTMiddleware (HS256, exp, sub, claim "dev")
        ├─► [Couche 5 : Intégrité]   HMACMiddleware (Cascade Session L1->L2->L3, ±ToleranceTime, CheckHMAC)
        │     └─► Signe également la réponse HTTP sortante (X-Timestamp, X-Signature)
        ├─► [Couche 6 : Réputation]  TrustScoreMiddleware (SteganoBanlist O(1), TrustScore == 0 -> 403, < 0.40 -> Quarantaine)
        └─► [Couche 7 : Privilèges]  ModeratorGuard (Grade >= 3) / AdminGuard (CIDR WireGuard + Grade Admin)
```

---

## 3. Arbitrages Structurels Majeurs

| Décision | Option Rejetée | Option Retenue & Justification |
| :--- | :--- | :--- |
| **Intégrité des requêtes/réponses** | JWT Bearer statique uniquement | **JWT + Ratchet HMAC rotatif bidirectionnel** ([`hmac.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/hmac.go), [`ratchet.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/ratchet.go)) : un JWT volé sans le `CurrentSecret` rotatif est inutilisable. Le serveur signe aussi ses réponses. |
| **Blocage IP à l'inscription** | Blacklist stricte par adresse IP | **Zéro blocage sec sur IP** : les IP 4G/CGNAT étant partagées, le sous-réseau (`/24` IPv4, `/48` IPv6) n'est utilisé que comme **signal faible** dans `EvaluateSignupRisk`. |
| **Sanction sur signaux faibles** | Rejeter l'inscription avec un message explicite | **Quarantaine silencieuse** (`TrustScore = 0.10 < 0.40`) : l'attaquant ne reçoit aucun indice sur la détection et ses publications restent confinées en modération (`force_quarantine`) avec ticket admin. |
| **Stockage des identités bannies** | Stocker emails/téléphones en clair dans `stegano_bans` | **Hashage HMAC-SHA256 cloisonné par namespace** ([`identity_hash.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/identity_hash.go)) + `expires_at` purgé automatiquement par le scheduler RGPD. |
| **Anti-bot Web/PWA** | Challenge HTML interstitiel devant toute l'API ou CAPTCHA visuel | **Cloudflare Turnstile** vérifié serveur-à-serveur dans [`turnstile_provider.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/turnstile_provider.go) : n'interrompt pas les clients mobiles JSON et élimine le `"web_bypass"`. |

---

# PARTIE II — SPÉCIFICATION TECHNIQUE, CRYPTOGRAPHIE, FLUX I/O ET EXPLOITATION

## 4. Pipeline Global des Middlewares I/O (`routes.go`)

Déclaré dans [`SetupCommonMiddlewares`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/routes.go#L50-L66), chaque appel HTTP ou handshake WebSocket traverse dans l'ordre strict :

### 4.1 Boucliers Périphériques : `MaxBodySize`, `RateLimiter`, `CORSMiddleware`, `ClientMetaMiddleware`

| Middleware | Fichier | Comportement exact aux I/O |
| :--- | :--- | :--- |
| **`MaxBodySize`** | [`body_limit.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/body_limit.go) | Plafonne la lecture TCP via `http.MaxBytesReader` à **2 MiB** (`2 << 20`) pour le JSON et **15 MiB** (`15 << 20`) pour `multipart/form-data`. Rejette immédiatement (`413 Payload Too Large`, `CodePayloadTooLarge`) si `Content-Length` dépasse la borne. |
| **`RateLimiter`** | [`rate_limit.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/rate_limit.go) | Compteur Redis `redis.RateLimits` par `c.ClientIP()` (fenêtre `UltraShortTTL = 10s`, plafond `rateLimitMaxRequests = 50`). **Fail-Open** si Redis est indisponible. Si l'utilisateur est identifié dans le contexte et dépasse 50 req/10s, publie `TrustTriggerSpamDetectedAuto` (`-0.05` TrustScore) et renvoie `429 Too Many Requests`. Un limiteur dédié `BillingMutationRateLimiter` protège les mutations de paiement. |
| **`CORSMiddleware`** | [`cors.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/cors.go) | Gère les en-têtes CORS et les pré-requêtes `OPTIONS` avant l'authentification. |
| **`ClientMetaMiddleware`** | [`client_meta.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/client_meta.go) | Normalise l'IP (`NormalizeClientIP`), extrait le port source (`X-Forwarded-Port`, `X-Real-Port`, `RemoteAddr`) et calcule `UserAgentHash` (`HashUserAgent`) dans `compliance_models.ClientMeta` pour la conformité LCEN, les logs structurés et le scoring anti ban-evasion. |

### 4.2 Garde Réseau & Privilèges : `AdminGuard` (WireGuard) & `ModeratorGuard`

Implémentés dans [`admin_guard.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/admin_guard.go) :
- **`AdminGuard`** :
  1. Vérifie que `c.ClientIP()` appartient au sous-réseau VPN WireGuard (`WIREGUARD_SUBNET`, fallback `10.8.0.0/24`). En cas d'échec ou de CIDR invalide (**Fail-Closed**), renvoie **`404 Not Found`** pour masquer l'existence des routes `/admin/*`.
  2. Vérifie via `cache_service.GetUserLite` que le grade est `UserGradeAdmin` (4) ou `MemberRoleAdmin` (1) ; sinon `403 Forbidden`.
- **`ModeratorGuard`** : autorise `Grade >= UserGradeModerator` (3) ou `MemberRoleAdmin` sur les routes `/moderation/*`.

---

## 5. Authentification JWT & Ratchet HMAC Bidirectionnel

### 5.1 Contrat JWT (`JWTMiddleware` & `GenerateToken`)

Dans [`utils.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/utils.go#L50-L70) et [`jwt.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/jwt.go) :
- Algorithme imposé : **HMAC-SHA256 (`HS256`)** signé avec `JWT_SECRET`. Tout autre algorithme est rejeté (`CodeInvalidSigningAlgorithm`).
- Claims obligatoires :
  - `sub` : `userID` (chaîne entière positive stricte).
  - `dev` : `firebaseInstallationID` (identifiant de session/appareil). Si absent, le token est rejeté avec `CodeObsoleteToken`.
  - `exp` / `iat` : horodatage Unix secondes (`JWTExpirationSeconds`).
- `JWTMiddleware` injecte `userID` et `firebaseInstallationID` dans le contexte Gin et enrichit `numan_log.WithUserID`.

### 5.2 Signature des Requêtes & Réponses (`HMACMiddleware`)

Implémenté dans [`hmac.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/hmac.go) et [`hmac_utils.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/hmac_utils.go) :

1. **En-têtes requis :** `X-Timestamp` (secondes Unix) et `X-Signature` (HMAC-SHA256 hexadécimal).
2. **Résolution de session en cascade :** `L1 Redis (LoadSessionFromCache) -> L2 MongoDB (MongoLoadSession) -> L3 PostgreSQL (FuncLoadSession)` avec réhydratation synchrone L1 et promotion asynchrone L2.
3. **Fenêtre anti-rejeu :** `|now - X-Timestamp| <= variables.ToleranceTimeSeconds` (sinon `401 CodeRequestExpired`).
4. **Chaîne signée canonique (`BuildStringToSign`) :**
   $$\text{StringToSign} = \text{Method} \parallel \text{"|"} \parallel \text{Path} \parallel \text{"|"} \parallel \text{Timestamp} \parallel \text{"|"} \parallel \text{BodyToSign}$$
   Pour `multipart/form-data`, `GetBodyToSign` extrait uniquement la part `data` afin de ne pas hasher les octets binaires des médias.
5. **Vérification constante (`hmac.Equal`) :** teste `session.CurrentSecret` ; en cas d'échec et si `now < session.ToleranceTime`, autorise `session.LastSecret` (fenêtre de tolérance de rotation).
6. **Signature de la réponse HTTP sortante :** `HMACMiddleware` capture la réponse via `responseBodyWriter`, calcule `HMAC-SHA256(usedSecret, Method|Path|RespTs|ResponseBody)` et positionne les en-têtes `X-Timestamp` et `X-Signature` sur la réponse retournée au client.

### 5.3 Rotation Cryptographique (Ratchet), Fenêtre de Tolérance & Tombstone L1

Implémenté dans [`ratchet.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/ratchet.go) :

```
newCurrentSecret = SHA256(CurrentSecret || LastSecret || MasterToken || FirebaseInstallationID)
newLastSecret    = CurrentSecret
ToleranceTime    = now + ToleranceTimeSeconds
```

- **Bouclier Tombstone L1 :** Avant toute lecture, `RotateRatchet` vérifie l'existence de la clé `{userID}:{firebaseInstallationID}` dans `redis.SessionBlacklist` (remplie en O(1) lors d'un `Hard Ban` ou d'une révocation). Si présente, la rotation échoue immédiatement en `403 Forbidden`.
- **Persistance :** Sauvegarde synchrone en L1 (`SetSessionInCache`) puis Write-Behind L2/L3 via `redis.EnqueueDB(..., EntitySession, ActionUpdate, TargetAll)`.

> **Point d'attention Web / PWA (Multi-onglets) :** Sur navigateur, plusieurs onglets partagent le même `firebase_installation_id`. Le frontend Web doit sérialiser les rotations Ratchet entre onglets (ex. via `navigator.locks` + `BroadcastChannel`) pour éviter qu'un onglet n'invalide `CurrentSecret` pendant qu'un autre émet une requête.

### 5.4 Renouvellement `/refresh/jwt` & `/refresh/master` + Sécurité WebSocket (`/ws`)

- **`POST /refresh/jwt` & `POST /refresh/master`** ([`routes.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/routes.go#L95-L96)) : Routes publiques dédiées gérant leur propre vérification cryptographique (Ratchet / `MasterToken`, `ResetRatchet` lors de la rotation du `MasterToken`).
- **WebSocket (`/ws`)** : Protégé au handshake par `JWTMiddleware` + `HMACMiddleware`, puis chaque trame JSON applicative applique la même discipline Timestamp + HMAC côté routeur WS.

---

## 6. Authentification Multifacteur (2FA : Email OTP, TOTP & Passkeys WebAuthn)

Orchestrée dans [`internal/service/two_factor_service`](https://github.com/QuentinRegnier/numan-backend/tree/main/server/internal/service/two_factor_service) et [`internal/pkg/security`](https://github.com/QuentinRegnier/numan-backend/tree/main/server/internal/pkg/security) :
- **PreAuthSession L1 (`redis.PreAuth`, TTL `5 min`) :** Stocke le challenge temporaire en RAM avec compteur d'échecs (`IncrementPreAuthAttempts`, purge automatique au-delà du quota).
- **Email OTP (`totp_otp.go`) :** Code à 6 chiffres hashé avant stockage dans `PreAuthSession.CodeHash`, comparé en temps constant (`hmac.Equal`).
- **TOTP (`totp_otp.go`) :** Secret TOTP généré côté serveur avec URI `otpauth://` (`BuildTOTPURI`).
- **Passkeys / FIDO2 (`passkey.go`) :** Vérification WebAuthn (`ES256` / `EdDSA`), contrôle du compteur de signature anti-clonage (`CodePasskeyCloneAlert`).

---

## 7. Système Complet Hard Ban Anti-Réinscription (Anti Ban-Evasion)

```mermaid
flowchart TD
    A["POST /signup (SignUpInput)"] --> B["SignUpInput.Validate()"]
    B -->|"Domaine jetable (yopmail, mailinator...)"| ERR400["400 DISPOSABLE_EMAIL_BLOCKED"]
    B -->|Valide| C["Etape 1 : Hashage HMAC-SHA256 cloisonne"]
    C --> D{"Blacklist L1 Redis O(1)<br/>ou fallback L3 Postgres ?"}
    D -->|"email_hash / phone_hash / firebase_id / hw_hash"| ERR403["403 USER_BANNED"]
    D -->|Clean| E["Attestation Materielle / Anti-Bot"]
    E -->|"iOS: App Attest + DeviceCheck bit0=1<br/>Android: Play Integrity fail<br/>Web: Turnstile fail"| ERRATT["403 DEVICE_ATTESTATION_FAILED / USER_BANNED"]
    E -->|OK| F["EvaluateSignupRisk (IP subnet + UA + DeviceInfo + Web)"]
    F -->|"Score >= 60"| Q["Quarantaine Silencieuse<br/>TrustScore = 0.10 + Ticket Admin"]
    F -->|"Score < 60"| N["Compte Standard<br/>TrustScore = 0.20"]
    Q & N --> G["Goroutine post-inscription :<br/>CheckMediaAgainstBannedUsers (PDQ)"]
    G -->|"pHash Hamming <= 31 ou SHA256 exact"| Q2["Retrograde TrustScore = 0.10<br/>+ Ticket Admin"]
```

### 7.1 Normalisation Canonique, Emails Jetables & Hashage HMAC-SHA256 Cloisonné

- **Normalisation ([`identity.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/domain/identity.go)) :**
  - `NormalizeCanonicalEmail` : `TrimSpace` → `ToLower` → suppression des alias `+tag` → suppression des points sur `gmail.com` et réécriture `googlemail.com` → `gmail.com`.
  - `NormalizePhoneE164` : conserve `+` initial et chiffres uniquement.
  - `IsDisposableEmailDomain` : rejette les domaines temporaires connus et leurs sous-domaines directs dans `SignUpInput.Validate()`.
- **Hashage HMAC-SHA256 ([`identity_hash.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/identity_hash.go)) :**
  - Utilise `NUMAN_IDENTITY_HMAC_SECRET` (fallback `JWT_SECRET`), cloisonné par préfixe de domaine (`email:`, `phone:`, `device:`, `cert:`) : `HashCanonicalEmail`, `HashPhoneE164`, `HashDeviceToken`, `HashCertification`.

### 7.2 Cascade L1 Redis O(1) ↔ L3 PostgreSQL & Purge RGPD

| Donnée bannie | Set Redis L1 (`redis.BanEvasionIdentityBlacklist`) | Table L3 PostgreSQL (`schema.sql`) | Purge RGPD (`expires_at`) |
| :--- | :--- | :--- | :--- |
| **Identifiant stégano** | `SteganoBanlist` (`"global"`) | `moderation.stegano_bans` (`user_id`, `stegano_id`) | `func_purge_expired_stegano_bans` |
| **Email canonique (HMAC)** | Clé `"email"` | `moderation.stegano_bans.email_hash` | `func_purge_expired_stegano_bans` |
| **Téléphone E.164 (HMAC)** | Clé `"phone"` | `moderation.stegano_bans.phone_hash` | `func_purge_expired_stegano_bans` |
| **Firebase ID / Hardware ID** | Clés `"device"` / `"hardware"` | `moderation.banned_devices` | `func_purge_expired_banned_devices` |
| **Certification (HMAC)** | Clé `"cert"` | `moderation.banned_certifications` | `func_purge_expired_banned_certifications` |

Service de cache en cascade : [`ban_evasion_cache_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/cache_service/ban_evasion_cache_service.go) (`IsEmailHashBannedCascade`, `IsPhoneHashBannedCascade`, `IsDeviceHashBannedCascade`, `IsCertificationHashBannedCascade`). Sur un cache miss L1 suivi d'un hit L3, la clé est immédiatement réhydratée dans Redis L1. Le job planifié [`runComplianceVaultExpirationPurge`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/scheduler_service/jobs_compliance_service.go) purge les entrées expirées en L3 et exécute `SRem` en L1.

### 7.3 Exécution Unifiée du Hard Ban (`EnforceAntiEvasionOnHardBan`)

Appelé à la fois par [`ExecuteAdminHardBanService`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/admin_service/execution_admin_hard_ban_service.go) et par le worker asynchrone [`enforceHardBanAndSteganoRevocation`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/worker/trust_score_worker.go), [`EnforceAntiEvasionOnHardBan`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/anti_ban_service/hard_ban_enforcer.go) exécute atomiquement :
1. Mise en blacklist L1 + L3 (`FuncRegisterSteganoBan`) de `email_hash`, `phone_hash` et `expires_at` (`SteganoBanRetention`).
2. Extraction de toutes les sessions révoquées : blacklist L1+L3 (`FuncRegisterBannedDevice`) de chaque `FirebaseInstallationID` et `hardware_id_hash`.
3. Marquage matériel persistant **Apple DeviceCheck** (`bit0 = true`) si `device_check_token` est présent dans `DeviceInfo`.
4. Marquage temporaire (TTL `24h`) du sous-réseau (`/24` ou `/48`) dans `BanEvasionSetRecentSubnet` (signal faible uniquement).
5. Blacklist L1+L3 (`FuncRegisterBannedCertification`) de toutes les certifications (`BadgeMetadata.CertHash`) portées par le compte.

---

## 8. Attestation Matérielle Mobile & Anti-Bot Web (`attestation_service`)

Orchestrée par le port DDD [`attestation_service.Provider`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/types.go) (injectable via `SetDefaultProvider` pour les tests unitaires sans appel réseau) et exposée sur `POST /signup` ([`signup_handler.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/handlers/auth_handlers/signup_handler.go)) :

### 8.1 iOS : Apple App Attest & Apple DeviceCheck (2 bits persistants)

Implémenté dans [`apple_provider.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/apple_provider.go) :
- **Apple App Attest :** vérifie la présence du `device_attestation_key_id` et du `device_attestation_token` encodé Base64.
- **Apple DeviceCheck :** signe un JWT `ES256` (`APPLE_DEVICECHECK_TEAM_ID`, `APPLE_DEVICECHECK_KEY_ID`, `APPLE_DEVICECHECK_PRIVATE_KEY`) et appelle :
  - `/v1/query_two_bits` à l'inscription : si `bit0 == true`, l'inscription est refusée (`403 CodeUserBanned`).
  - `/v1/update_two_bits` lors d'un Hard Ban : écrit `bit0 = true` côté Apple (persiste même après désinstallation de l'app ou réinitialisation).

### 8.2 Android : Google Play Integrity API & `hardware_id_hash`

Implémenté dans [`google_provider.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/google_provider.go) :
- Appelle `POST /v1/{GOOGLE_PLAY_PACKAGE_NAME}:decodeIntegrityToken`.
- Valide `MEETS_DEVICE_INTEGRITY` (ou `MEETS_STRONG_INTEGRITY` si `AttestationAndroidRequireStrong = true`). Rejette `MEETS_BASIC_INTEGRITY` seul (émulateurs/appareils rootés non certifiés).
- Contrôle systématiquement `hardware_id_hash` contre la blacklist L1/L3 `moderation.banned_devices`.

### 8.3 Web / Desktop / PWA : Cloudflare Turnstile & Contraintes Navigateur

Implémenté dans [`turnstile_provider.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/turnstile_provider.go) :
- Lorsque `AttestationEnforcementEnabled = true` et `AttestationRequireWebTurnstile = true`, `platform: "web"` exige un jeton Turnstile validé serveur-à-serveur auprès de `/turnstile/v0/siteverify` (`CLOUDFLARE_TURNSTILE_SECRET_KEY`).
- **Limite intrinsèque des navigateurs :** aucun navigateur desktop/PWA ne fournit d'identifiant matériel non effaçable ; un utilisateur peut régénérer `firebase_installation_id` en vidant `IndexedDB`. C'est pourquoi le Web reçoit un signal faible additionnel (`SignupRiskScoreWebNoHardwareAttest = 20`) dans `EvaluateSignupRisk`.

---

## 9. Signaux Métier, TrustScore & Quarantaine Silencieuse

### 9.1 `TrustScoreMiddleware` & Zone de Quarantaine (`< 0.40`)

Implémenté dans [`trust_score.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/trust_score.go) :
- Vérifie en O(1) `redis.SteganoBanlist` (`403 CodeSteganoBanned`).
- Charge `UserLite` (`L1 -> L2 -> L3`) : si `TrustScore <= 0.00`, bloque immédiatement (`403 CodeUserBanned`).
- Si `TrustScore < TrustThresholdStandard` (`0.40`), injecte `force_quarantine = true` dans le contexte Gin : les publications et médias du compte partent directement en file de modération (`Visibility = Quarantine`).

### 9.2 Scoring Réseau & Comportemental à l'Inscription (`EvaluateSignupRisk`)

Implémenté dans [`risk_scoring_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/anti_ban_service/risk_scoring_service.go) :

| Signal faible | Poids par défaut | Source |
| :--- | :---: | :--- |
| Vélocité sous-réseau (`/24` IPv4, `/48` IPv6) $\ge 5$ / `1h` | `+30` | `ClientMetaMiddleware` + `redis.SignupRiskVelocity` |
| Hard Ban récent sur le même sous-réseau (`< 24h`) | `+35` | `BanEvasionSetRecentSubnet` |
| Vélocité `UserAgentHash` $\ge 5$ / `1h` | `+25` | `ClientMetaMiddleware` + `redis.SignupRiskVelocity` |
| Marqueurs `DeviceInfo` suspects (`is_emulator`, `is_rooted`, `is_jailbroken`, `frida_detected`, `hook_detected`) | `+25` | `SignUpInput.DeviceInfo` |
| Inscription Web sans identifiant matériel persistant | `+20` | `platform == "web"` et `hardware_id_hash == ""` |
| Attestation mobile absente/non vérifiée (mode observation) | `+15` | `AttestationResult.Verified == false` |

Si `RiskScore >= SignupRiskQuarantineThreshold` (`60`), le compte est créé **sans erreur apparente** avec `TrustScore = TrustScoreSilentQuarantine` (`0.10`), et `RaiseModerationEvasionAlert` crée un ticket prioritaire dans `ModerationQueueAdmin`.

### 9.3 Empreintes Visuelles PDQ (`media_visual_index`) & Blacklist de Certifications

- **Ré-upload média ([`media_reupload_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/anti_ban_service/media_reupload_service.go)) :** Après inscription avec avatar (`ProfilePictureID > 0`), une goroutine détachée compare le SHA-256 et la distance de Hamming PDQ (256 bits) dans `content.media_visual_index` contre les médias des comptes présents dans `moderation.stegano_bans` (`content.func_list_banned_user_media_pdq`). En cas de correspondance ($\text{SHA-256}$ exact ou $\text{Hamming} \le 31$), le compte est rétrogradé silencieusement à `TrustScore = 0.10` et un ticket est ouvert en modération admin.
- **Certifications officielles ([`add_certification_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/auth_service/add_certification_service.go)) :** Stocke `CertHash = HashCertification(prestataire, certification_id)` sur `BadgeMetadata` et bloque toute tentative de ré-utilisation d'une certification associée à un compte hard-banni.

---

## 10. Paramètres Dynamiques Hot-Reload (`internal/variables`)

Toutes les variables de politique anti-ban-évasion et d'attestation sont définies dans [`anti_ban_evasion_constants.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/variables/anti_ban_evasion_constants.go) et enregistrées sous la catégorie `"anti_ban_evasion"` dans [`registry_init.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/variables/registry_init.go#L481-L512) (pilotables à chaud via `PATCH /admin/variables/update` avec propagation inter-pods Redis Pub/Sub).

---

## 11. Cartographie Complète du Code (Liens GitHub Directs)

| Composant | Fichier |
| :--- | :--- |
| **Routage & Chaîne Middlewares** | [`server/internal/api/routes.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/routes.go) |
| **Middlewares Périphériques & Réseau** | [`body_limit.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/body_limit.go), [`rate_limit.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/rate_limit.go), [`cors.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/cors.go), [`client_meta.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/client_meta.go), [`admin_guard.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/admin_guard.go) |
| **Middlewares Auth & Réputation** | [`jwt.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/jwt.go), [`hmac.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/hmac.go), [`trust_score.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/middleware/trust_score.go) |
| **Cryptographie, Ratchet & Identité** | [`ratchet.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/ratchet.go), [`hmac_utils.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/hmac_utils.go), [`identity_hash.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/identity_hash.go), [`identity.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/domain/identity.go), [`passkey.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/passkey.go), [`totp_otp.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/pkg/security/totp_otp.go) |
| **Inscription, Login & Certifications** | [`signup_io_models.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/domain/models/auth_models/signup_io_models.go), [`signup_handler.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/api/handlers/auth_handlers/signup_handler.go), [`create_user_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/auth_service/create_user_service.go), [`login_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/auth_service/login_service.go), [`add_certification_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/auth_service/add_certification_service.go) |
| **Attestation Matérielle & Turnstile** | [`types.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/types.go), [`attestation_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/attestation_service.go), [`apple_provider.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/apple_provider.go), [`google_provider.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/google_provider.go), [`turnstile_provider.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/attestation_service/turnstile_provider.go) |
| **Anti Ban-Evasion & Scoring** | [`hard_ban_enforcer.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/anti_ban_service/hard_ban_enforcer.go), [`risk_scoring_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/anti_ban_service/risk_scoring_service.go), [`media_reupload_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/anti_ban_service/media_reupload_service.go) |
| **Caches L1, Persistance L3 & Purge RGPD** | [`collections.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/repository/redis/collections.go), [`ban_evasion_cache_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/cache_service/ban_evasion_cache_service.go), [`func_register_stegano_ban.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/repository/postgres/func_register_stegano_ban.go), [`func_ban_evasion.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/repository/postgres/func_ban_evasion.go), [`jobs_compliance_service.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/service/scheduler_service/jobs_compliance_service.go), [`schema.sql`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/schema.sql) |
| **Variables Dynamiques & Erreurs** | [`anti_ban_evasion_constants.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/variables/anti_ban_evasion_constants.go), [`registry_init.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/variables/registry_init.go), [`app_error.go`](https://github.com/QuentinRegnier/numan-backend/blob/main/server/internal/domain/numan_error/app_error.go) |
