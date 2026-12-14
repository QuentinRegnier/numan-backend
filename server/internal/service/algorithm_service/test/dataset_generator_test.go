package algorithm_simulation_test

import (
	"fmt"
	"math"
	"math/rand"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # MODÈLES DE SIMULATION DÉTERMINISTE À GRANDE ÉCHELLE (~1 350 POSTS, 10 PERSONAS)
// ############################################################################

// simTheme définit une famille thématique avec ses hashtags et son voisinage naturel.
type simTheme struct {
	Name string
	Tags []string
}

// simThemeBridge décrit une passerelle sémantique naturelle entre deux thèmes
// (ex: cuisine <-> voyage, tech <-> gaming/cinema/actualite/musique).
type simThemeBridge struct {
	ThemeA     string
	ThemeB     string
	BridgeTags []string // Tags qui co-occurrent naturellement entre ThemeA et ThemeB
	PostCount  int      // Nombre de posts passerelles à générer pour nourrir le Graphe de Markov
}

// simAuthor décrit un auteur simulé avec son grade, son TrustScore et son embedding social 64D.
type simAuthor struct {
	ID         int64
	Username   string
	Role       string // "standard", "friend", "vip", "spammer", "certified", "quarantine"
	Grade      int
	TrustScore float64
	Community  string
	SocEmbed   []float32
}

// simPost associe un PostPayload réel du domaine (avec télémétrie complète) à des métadonnées d'analyse.
type simPost struct {
	Payload        post_models.PostPayload
	Theme          string
	SecondaryTheme string // Renseigné pour les posts passerelles inter-thèmes (ex: cuisine+voyage)
	Archetype      string
	AgeHours       float64
	Author         simAuthor
}

// simPersona décrit un client simulé avec ses TopTags, ses thèmes préférés, ses thèmes voisins attendus,
// ses relations sociales et son vecteur utilisateur déterministe û ∈ R^224.
type simPersona struct {
	ID              int64
	Name            string
	Description     string
	PreferredThemes []string
	AdjacentThemes  []string // Thèmes proches attendus via 1-Hop / Ponts Markov (ex: voyage pour cuisine)
	TopTags         []string
	PreferredHour   int
	ConfidenceScore float64
	Lang            int
	LangWeights     map[int]float64 // Jauge multi-langues (ex: {FR:0.50, ES:0.30, EN:0.20}) — nil = mono-langue stricte
	FriendIDs       map[int64]bool
	FollowedVIPIDs  []int64
	MailboxPosts    []simMailboxEntry
	UserVec         []float32
}

// simMailboxEntry représente un post déposé dans la boîte aux lettres sociale (FeedsMailbox).
type simMailboxEntry struct {
	PostID    int64
	AuthorID  int64
	Timestamp int64
}

// simDataset regroupe tout l'univers déterministe de test.
type simDataset struct {
	ReferenceTime time.Time
	Themes        []simTheme
	Bridges       []simThemeBridge
	Authors       map[int64]simAuthor
	Posts         []simPost
	PostsByID     map[int64]simPost
	TagEmbeddings map[string][]float32
	Personas      []simPersona
}

const simMasterSeed int64 = 20261213

var defaultThemes = []simTheme{
	{Name: "tech", Tags: []string{"golang", "rust", "devops", "ia", "backend", "hardware"}},
	{Name: "sport", Tags: []string{"running", "trail", "marathon", "fitness", "nutrition", "velo"}},
	{Name: "voyage", Tags: []string{"voyage", "randonnee", "alpes", "camping", "photographie", "thailande"}},
	{Name: "cuisine", Tags: []string{"cuisine", "recette", "patisserie", "gastronomie", "boulangerie", "streetfood"}},
	{Name: "gaming", Tags: []string{"gaming", "esport", "rpg", "indiegame", "streaming", "scifi"}},
	{Name: "musique", Tags: []string{"musique", "electro", "vinyl", "concert", "guitare", "bande_son"}},
	{Name: "cinema", Tags: []string{"cinema", "film", "serie", "realisation", "critique", "animation"}},
	{Name: "actualite", Tags: []string{"actualite", "politique", "economie", "climat", "science", "societe"}},
}

// defaultThemeBridges modélise les passerelles culturelles/sémantiques réelles entre thèmes.
// Ces posts nourrissent organiquement le Graphe de Markov (UpdateTagCooccurrences) et
// permettent de vérifier si l'algo fait émerger des recommandations "proches mais pas trop loin".
var defaultThemeBridges = []simThemeBridge{
	{ThemeA: "cuisine", ThemeB: "voyage", BridgeTags: []string{"cuisine", "voyage", "thailande", "streetfood", "gastronomie", "recette"}, PostCount: 45},
	{ThemeA: "tech", ThemeB: "gaming", BridgeTags: []string{"ia", "hardware", "gaming", "indiegame", "streaming", "devops"}, PostCount: 40},
	{ThemeA: "tech", ThemeB: "actualite", BridgeTags: []string{"ia", "science", "economie", "climat", "actualite", "backend"}, PostCount: 40},
	{ThemeA: "tech", ThemeB: "cinema", BridgeTags: []string{"ia", "cinema", "scifi", "realisation", "animation", "hardware"}, PostCount: 30},
	{ThemeA: "tech", ThemeB: "musique", BridgeTags: []string{"ia", "electro", "musique", "hardware", "streaming"}, PostCount: 25},
	{ThemeA: "gaming", ThemeB: "cinema", BridgeTags: []string{"gaming", "rpg", "cinema", "film", "serie", "scifi", "animation"}, PostCount: 40},
	{ThemeA: "gaming", ThemeB: "musique", BridgeTags: []string{"gaming", "streaming", "musique", "electro", "bande_son", "concert"}, PostCount: 30},
	{ThemeA: "musique", ThemeB: "cinema", BridgeTags: []string{"musique", "bande_son", "cinema", "film", "critique", "concert"}, PostCount: 35},
	{ThemeA: "sport", ThemeB: "voyage", BridgeTags: []string{"trail", "randonnee", "alpes", "velo", "camping", "voyage"}, PostCount: 40},
	{ThemeA: "sport", ThemeB: "cuisine", BridgeTags: []string{"nutrition", "fitness", "recette", "cuisine", "running"}, PostCount: 35},
	{ThemeA: "voyage", ThemeB: "actualite", BridgeTags: []string{"voyage", "climat", "photographie", "actualite", "societe"}, PostCount: 20},
}

// buildDeterministicDataset génère un univers 100% reproductible d'environ 1 380 posts
// (organiques, passerelles inter-thèmes, amis, VIP, spammeur, signalés, quarantaine, EN),
// avec métriques complètes (likes, commentaires, vues, télémétrie dwell_sum/dwell_sq/clicks)
// et 10 personas clients avec vecteurs utilisateurs déterministes.
func buildDeterministicDataset(now time.Time) *simDataset {
	rng := rand.New(rand.NewSource(simMasterSeed))
	nowUTC := now.UTC()

	ds := &simDataset{
		ReferenceTime: nowUTC,
		Themes:        defaultThemes,
		Bridges:       defaultThemeBridges,
		Authors:       make(map[int64]simAuthor),
		PostsByID:     make(map[int64]simPost),
		TagEmbeddings: make(map[string][]float32),
	}

	// 1. Embeddings 128D par cluster thématique, avec corrélation géométrique modérée entre thèmes voisins
	//    (pour refléter la proximité sémantique réelle dans l'espace vectoriel, comme le ferait une SVD sur H).
	themeCentroids := make(map[string][]float32, len(defaultThemes))
	for themeIdx, th := range defaultThemes {
		centroid := make([]float32, variables.VectorDimCat)
		blockStart := themeIdx * 16
		for d := 0; d < variables.VectorDimCat; d++ {
			if d >= blockStart && d < blockStart+16 {
				centroid[d] = 0.85 + float32(rng.Float64()*0.30)
			} else {
				centroid[d] = float32(rng.NormFloat64() * 0.025)
			}
		}
		normalizeSliceL2(centroid)
		themeCentroids[th.Name] = centroid
	}

	// Injection d'une proximité douce (~0.25) entre centroïdes reliés par defaultThemeBridges
	blendedCentroids := make(map[string][]float32, len(defaultThemes))
	for _, th := range defaultThemes {
		v := make([]float32, variables.VectorDimCat)
		copy(v, themeCentroids[th.Name])
		for _, br := range defaultThemeBridges {
			var other string
			if br.ThemeA == th.Name {
				other = br.ThemeB
			} else if br.ThemeB == th.Name {
				other = br.ThemeA
			}
			if other != "" {
				oc := themeCentroids[other]
				for d := 0; d < variables.VectorDimCat; d++ {
					v[d] += 0.16 * oc[d]
				}
			}
		}
		normalizeSliceL2(v)
		blendedCentroids[th.Name] = v
	}

	for _, th := range defaultThemes {
		base := blendedCentroids[th.Name]
		for _, tag := range th.Tags {
			tagVec := make([]float32, variables.VectorDimCat)
			for d := 0; d < variables.VectorDimCat; d++ {
				tagVec[d] = base[d] + float32(rng.NormFloat64()*0.07)
			}
			normalizeSliceL2(tagVec)
			ds.TagEmbeddings[tag] = tagVec
		}
	}

	// 2. Embeddings sociaux 64D par communauté
	communityCentroids := make(map[string][]float32, len(defaultThemes))
	for themeIdx, th := range defaultThemes {
		soc := make([]float32, variables.VectorDimSoc)
		blockStart := themeIdx * 8
		for d := 0; d < variables.VectorDimSoc; d++ {
			if d >= blockStart && d < blockStart+8 {
				soc[d] = 0.85 + float32(rng.Float64()*0.30)
			} else {
				soc[d] = float32(rng.NormFloat64() * 0.03)
			}
		}
		normalizeSliceL2(soc)
		communityCentroids[th.Name] = soc
	}

	makeSocEmbed := func(community string) []float32 {
		base := communityCentroids[community]
		out := make([]float32, variables.VectorDimSoc)
		for d := 0; d < variables.VectorDimSoc; d++ {
			v := float32(0)
			if base != nil {
				v = base[d]
			}
			out[d] = v + float32(rng.NormFloat64()*0.06)
		}
		normalizeSliceL2(out)
		return out
	}

	// 3. Création d'un écosystème riche d'auteurs (160 créateurs organiques + amis + VIP + cas limites)
	registerAuthor := func(a simAuthor) simAuthor {
		ds.Authors[a.ID] = a
		return a
	}

	// 150 créateurs organiques par thème et par langue (3 600 auteurs au total)
	// pour que chaque auteur publie à un rythme réaliste (~1-3 posts / 24h) sur 10 000+ posts/langue.
	organicByLangTheme := map[int]map[string][]simAuthor{
		variables.LangFR: make(map[string][]simAuthor),
		variables.LangEN: make(map[string][]simAuthor),
		variables.LangES: make(map[string][]simAuthor),
	}
	nextAuthorID := int64(1000)
	for _, langCode := range []int{variables.LangFR, variables.LangEN, variables.LangES} {
		iso := variables.LangToISO(langCode)
		for _, th := range defaultThemes {
			for k := 0; k < 150; k++ {
				grade := variables.UserGradeUser
				trust := 0.50 + rng.Float64()*0.30
				role := "standard"
				if k < 15 {
					grade = variables.UserGradeCertified
					trust = 0.82 + rng.Float64()*0.12
					role = "certified"
				}
				a := registerAuthor(simAuthor{
					ID:         nextAuthorID,
					Username:   fmt.Sprintf("%s_%s_%03d", iso, th.Name, k+1),
					Role:       role,
					Grade:      grade,
					TrustScore: trust,
					Community:  th.Name,
					SocEmbed:   makeSocEmbed(th.Name),
				})
				organicByLangTheme[langCode][th.Name] = append(organicByLangTheme[langCode][th.Name], a)
				nextAuthorID++
			}
		}
	}
	organicByTheme := organicByLangTheme[variables.LangFR]

	// Amis directs par univers (IDs 301..308)
	friendTech := registerAuthor(simAuthor{ID: 301, Username: "ami_lucas_tech", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.72, Community: "tech", SocEmbed: makeSocEmbed("tech")})
	friendVoyage := registerAuthor(simAuthor{ID: 302, Username: "amie_chloe_alpes", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.76, Community: "voyage", SocEmbed: makeSocEmbed("voyage")})
	friendSport := registerAuthor(simAuthor{ID: 303, Username: "ami_hugo_trail", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.68, Community: "sport", SocEmbed: makeSocEmbed("sport")})
	friendCuisine := registerAuthor(simAuthor{ID: 304, Username: "amie_claire_chef", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.74, Community: "cuisine", SocEmbed: makeSocEmbed("cuisine")})
	friendGaming := registerAuthor(simAuthor{ID: 305, Username: "ami_theo_rpg", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.71, Community: "gaming", SocEmbed: makeSocEmbed("gaming")})
	friendMusique := registerAuthor(simAuthor{ID: 306, Username: "amie_nina_vinyl", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.73, Community: "musique", SocEmbed: makeSocEmbed("musique")})
	friendCinema := registerAuthor(simAuthor{ID: 307, Username: "amie_lea_cine", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.70, Community: "cinema", SocEmbed: makeSocEmbed("cinema")})
	friendActu := registerAuthor(simAuthor{ID: 308, Username: "ami_marc_science", Role: "friend", Grade: variables.UserGradeUser, TrustScore: 0.77, Community: "actualite", SocEmbed: makeSocEmbed("actualite")})

	// 2 Créateurs VIP ("Justin Bieber" — Fan-out-on-Read)
	vipTech := registerAuthor(simAuthor{ID: 401, Username: "vip_tech_guru", Role: "vip", Grade: variables.UserGradeParter, TrustScore: 0.96, Community: "tech", SocEmbed: makeSocEmbed("tech")})
	vipCuisine := registerAuthor(simAuthor{ID: 402, Username: "vip_chef_etoile", Role: "vip", Grade: variables.UserGradeParter, TrustScore: 0.94, Community: "cuisine", SocEmbed: makeSocEmbed("cuisine")})

	// Cas limites : Spammeur, Quarantaine
	spammerAuthor := registerAuthor(simAuthor{ID: 501, Username: "spammer_flood", Role: "spammer", Grade: variables.UserGradeUser, TrustScore: 0.50, Community: "actualite", SocEmbed: makeSocEmbed("actualite")})
	quarantineAuthor := registerAuthor(simAuthor{ID: 502, Username: "compte_quarantaine", Role: "quarantine", Grade: variables.UserGradeUser, TrustScore: 0.25, Community: "tech", SocEmbed: makeSocEmbed("tech")})

	// Helper d'ajout de post avec génération réaliste de télémétrie (dwell_sum, dwell_sq, clicks)
	nextPostID := int64(10001)
	addPost := func(
		author simAuthor,
		theme string,
		secondaryTheme string,
		archetype string,
		ageHours float64,
		likes, comments, views, mediaCount, reports, priority, lang int,
		avgDwellMs float64,
		clickRate float64,
		hashtags, indirectTags []string,
	) simPost {
		createdAt := nowUTC.Add(-time.Duration(ageHours * float64(time.Hour)))
		createdMs := domain.TimeToMillis(createdAt)
		mediaIDs := make([]int64, mediaCount)
		for m := 0; m < mediaCount; m++ {
			mediaIDs[m] = nextPostID*10 + int64(m+1)
		}

		// Auto-tag auteur (user_{id}) comme en production pour le Fan-out-on-Read VIP
		allTags := make([]string, 0, len(hashtags)+1)
		allTags = append(allTags, hashtags...)
		allTags = append(allTags, fmt.Sprintf("%s%d", variables.AuthorTagPrefix, author.ID))

		// Simulation de la télémétrie cumulée cohérente avec ViewCount et l'archétype :
		// E[dwell] = avgDwellMs, Var[dwell] ≈ (0.35 * avgDwellMs)^2 -> sum(tau^2) = n * (mu^2 + sigma^2)
		nViews := math.Max(1.0, float64(views))
		sigmaDwell := avgDwellMs * 0.35
		dwellSum := nViews * avgDwellMs
		dwellSq := nViews * (avgDwellMs*avgDwellMs + sigmaDwell*sigmaDwell)
		clicks := int(math.Round(nViews * clickRate))

		payload := post_models.PostPayload{
			ID:                nextPostID,
			UserID:            author.ID,
			Content:           fmt.Sprintf("[%s/%s] Post #%d par %s (tags: %v)", theme, archetype, nextPostID, author.Username, hashtags),
			Hashtags:          allTags,
			IndirectHashtags:  indirectTags,
			MediaIDs:          mediaIDs,
			Visibility:        variables.PostVisibilityAll,
			PriorityLevel:     priority,
			LikeCount:         likes,
			CommentCount:      comments,
			ViewCount:         views,
			ReportCount:       reports,
			HasMedia:          mediaCount > 0,
			Lang:              lang,
			TelemetryDwellSum: dwellSum,
			TelemetryDwellSq:  dwellSq,
			TelemetryClicks:   clicks,
			CreatedAt:         createdMs,
			UpdatedAt:         createdMs,
		}
		sp := simPost{
			Payload:        payload,
			Theme:          theme,
			SecondaryTheme: secondaryTheme,
			Archetype:      archetype,
			AgeHours:       ageHours,
			Author:         author,
		}
		ds.Posts = append(ds.Posts, sp)
		ds.PostsByID[payload.ID] = sp
		nextPostID++
		return sp
	}

	// 4. POSTS ORGANIQUES SYMÉTRIQUES DANS LES 3 MAGASINS (FR, EN, ES) :
	//    1 000 posts par thème × 8 thèmes = 8 000 posts organiques/langue (24 000 organiques au total),
	//    avec EXACTEMENT la même distribution d'archétypes et d'engagement dans chaque langue.
	for _, langCode := range []int{variables.LangFR, variables.LangEN, variables.LangES} {
		authorsByTheme := organicByLangTheme[langCode]
		for _, th := range defaultThemes {
			authors := authorsByTheme[th.Name]
			pickTags := func(count int) []string {
				if count > len(th.Tags) {
					count = len(th.Tags)
				}
				perm := rng.Perm(len(th.Tags))
				out := make([]string, 0, count)
				for i := 0; i < count; i++ {
					out = append(out, th.Tags[perm[i]])
				}
				return out
			}

			// 15 Mega-viraux très récents (< 3h, fort dwell time, fort taux de clic)
			for k := 0; k < 15; k++ {
				a := authors[k%15]
				views := 8000 + rng.Intn(14000)
				likes := int(float64(views) * (0.08 + rng.Float64()*0.07))
				comments := int(float64(likes) * (0.08 + rng.Float64()*0.08))
				addPost(a, th.Name, "", "mega_viral_fresh", 0.5+rng.Float64()*2.5,
					likes, comments, views, 1+rng.Intn(3), 0, 1, langCode,
					9500+rng.Float64()*4500, 0.14+rng.Float64()*0.08,
					pickTags(2+rng.Intn(2)), nil)
			}

			// 65 Viraux récents (1-10h)
			for k := 0; k < 65; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 2500 + rng.Intn(5500)
				likes := int(float64(views) * (0.06 + rng.Float64()*0.06))
				comments := int(float64(likes) * (0.07 + rng.Float64()*0.09))
				addPost(a, th.Name, "", "viral_recent", 1.0+rng.Float64()*9.0,
					likes, comments, views, rng.Intn(3), 0, 0, langCode,
					6500+rng.Float64()*3500, 0.09+rng.Float64()*0.06,
					pickTags(2+rng.Intn(2)), nil)
			}

			// 120 Posts très frais montants (0.2-2.5h)
			for k := 0; k < 120; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 150 + rng.Intn(600)
				likes := int(float64(views) * (0.09 + rng.Float64()*0.09))
				comments := int(float64(likes) * (0.10 + rng.Float64()*0.12))
				addPost(a, th.Name, "", "fresh_rising", 0.2+rng.Float64()*2.3,
					likes, comments, views, rng.Intn(2), 0, 0, langCode,
					5000+rng.Float64()*3000, 0.11+rng.Float64()*0.07,
					pickTags(2), nil)
			}

			// 320 Posts solides de la journée (2-22h)
			for k := 0; k < 320; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 600 + rng.Intn(2200)
				likes := int(float64(views) * (0.04 + rng.Float64()*0.06))
				comments := int(float64(likes) * (0.06 + rng.Float64()*0.10))
				addPost(a, th.Name, "", "daily_solid", 2.0+rng.Float64()*20.0,
					likes, comments, views, rng.Intn(2), 0, 0, langCode,
					4000+rng.Float64()*3000, 0.06+rng.Float64()*0.06,
					pickTags(2+rng.Intn(2)), nil)
			}

			// 150 Pépites de niche (faible volume, très haut engagement relatif + long temps de lecture)
			for k := 0; k < 150; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 90 + rng.Intn(350)
				likes := int(float64(views) * (0.15 + rng.Float64()*0.15))
				comments := int(float64(likes) * (0.18 + rng.Float64()*0.18))
				addPost(a, th.Name, "", "niche_gem", 1.0+rng.Float64()*18.0,
					likes, comments, views, 1+rng.Intn(2), 0, 0, langCode,
					11000+rng.Float64()*6000, 0.18+rng.Float64()*0.10,
					pickTags(3), nil)
			}

			// 60 Posts avec tags indirects issus des commentaires (pondération 0.65)
			for k := 0; k < 60; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 700 + rng.Intn(1800)
				likes := int(float64(views) * (0.05 + rng.Float64()*0.05))
				comments := int(float64(likes) * (0.12 + rng.Float64()*0.10))
				tags := pickTags(3)
				addPost(a, th.Name, "", "indirect_tag", 2.0+rng.Float64()*16.0,
					likes, comments, views, 1, 0, 0, langCode,
					5500+rng.Float64()*2500, 0.08+rng.Float64()*0.05,
					tags[:1], tags[1:])
			}

			// 90 Vieillissants dans la fenêtre de grâce (24-66h)
			for k := 0; k < 90; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 4000 + rng.Intn(9000)
				likes := int(float64(views) * (0.07 + rng.Float64()*0.05))
				comments := int(float64(likes) * (0.08 + rng.Float64()*0.07))
				addPost(a, th.Name, "", "aging_grace", 24.0+rng.Float64()*42.0,
					likes, comments, views, 1+rng.Intn(2), 0, 0, langCode,
					7000+rng.Float64()*3000, 0.10+rng.Float64()*0.05,
					pickTags(2), nil)
			}

			// 60 Très anciens post-grâce (78-130h -> déclin exponentiel D_exp)
			for k := 0; k < 60; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 9000 + rng.Intn(12000)
				likes := int(float64(views) * (0.08 + rng.Float64()*0.05))
				comments := int(float64(likes) * (0.09 + rng.Float64()*0.06))
				addPost(a, th.Name, "", "old_post_grace", 78.0+rng.Float64()*52.0,
					likes, comments, views, 2, 0, 0, langCode,
					8000+rng.Float64()*3000, 0.10+rng.Float64()*0.05,
					pickTags(2), nil)
			}

			// 120 Bruit de fond (faible engagement, faible dwell time)
			for k := 0; k < 120; k++ {
				a := authors[rng.Intn(len(authors))]
				views := 40 + rng.Intn(220)
				likes := 1 + rng.Intn(8)
				comments := rng.Intn(3)
				addPost(a, th.Name, "", "low_engagement", 3.0+rng.Float64()*20.0,
					likes, comments, views, 0, 0, 0, langCode,
					1200+rng.Float64()*1200, 0.01+rng.Float64()*0.02,
					pickTags(2), nil)
			}
		}
	}

	// 5. POSTS PASSERELLES INTER-THÈMES SYMÉTRIQUES DANS LES 3 LANGUES (~2 100 posts/langue = ~6 300 posts)
	//    Total par langue : ~10 100 posts/langue -> ~30 400 posts au total !
	for _, langCode := range []int{variables.LangFR, variables.LangEN, variables.LangES} {
		authorsByTheme := organicByLangTheme[langCode]
		for _, br := range defaultThemeBridges {
			authorsA := authorsByTheme[br.ThemeA]
			authorsB := authorsByTheme[br.ThemeB]
			perLangCount := br.PostCount * 5
			for k := 0; k < perLangCount; k++ {
				var author simAuthor
				primaryTheme, secondaryTheme := br.ThemeA, br.ThemeB
				if k%2 == 0 {
					author = authorsA[rng.Intn(len(authorsA))]
				} else {
					author = authorsB[rng.Intn(len(authorsB))]
					primaryTheme, secondaryTheme = br.ThemeB, br.ThemeA
				}
				perm := rng.Perm(len(br.BridgeTags))
				tagCount := 3
				if len(br.BridgeTags) >= 4 && k%3 == 0 {
					tagCount = 4
				}
				if tagCount > len(br.BridgeTags) {
					tagCount = len(br.BridgeTags)
				}
				tags := make([]string, 0, tagCount)
				for i := 0; i < tagCount; i++ {
					tags = append(tags, br.BridgeTags[perm[i]])
				}

				ageHours := 0.8 + rng.Float64()*22.0
				views := 500 + rng.Intn(4500)
				likes := int(float64(views) * (0.06 + rng.Float64()*0.08))
				comments := int(float64(likes) * (0.08 + rng.Float64()*0.10))
				addPost(author, primaryTheme, secondaryTheme, "bridge_cross_theme", ageHours,
					likes, comments, views, 1+rng.Intn(2), 0, 0, langCode,
					6000+rng.Float64()*4500, 0.09+rng.Float64()*0.07,
					tags, nil)
			}
		}
	}

	// 6. POSTS D'AMIS DIRECTS (32 posts répartis sur 8 amis -> Mailbox Sociale + FriendBoost B(u,p))
	mailboxes := make(map[string][]simMailboxEntry)
	pushMB := func(personaKey string, sp simPost) {
		mailboxes[personaKey] = append(mailboxes[personaKey], simMailboxEntry{
			PostID:    sp.Payload.ID,
			AuthorID:  sp.Payload.UserID,
			Timestamp: sp.Payload.CreatedAt,
		})
	}

	type friendSpec struct {
		author  simAuthor
		theme   string
		tags    []string
		targets []string
	}
	friendSpecs := []friendSpec{
		{friendTech, "tech", []string{"golang", "backend"}, []string{"alice", "hannah"}},
		{friendVoyage, "voyage", []string{"randonnee", "alpes"}, []string{"alice", "emma", "hannah"}},
		{friendSport, "sport", []string{"running", "trail"}, []string{"bob", "hannah"}},
		{friendCuisine, "cuisine", []string{"recette", "streetfood"}, []string{"chloe", "hannah"}},
		{friendGaming, "gaming", []string{"rpg", "indiegame"}, []string{"david", "hannah"}},
		{friendMusique, "musique", []string{"electro", "vinyl"}, []string{"farid", "hannah"}},
		{friendCinema, "cinema", []string{"film", "critique"}, []string{"david", "hannah"}},
		{friendActu, "actualite", []string{"science", "climat"}, []string{"gabriel", "hannah"}},
	}
	for _, fs := range friendSpecs {
		for k := 0; k < 4; k++ {
			views := 60 + k*70
			likes := 10 + k*12
			comments := 3 + k*3
			sp := addPost(fs.author, fs.theme, "", "friend_post", 0.4+float64(k)*2.2,
				likes, comments, views, 1, 0, 0, variables.LangFR,
				4500+float64(k)*600, 0.12,
				fs.tags, nil)
			for _, pk := range fs.targets {
				pushMB(pk, sp)
			}
		}
	}

	// 7. POSTS VIP ("Justin Bieber" — 10 posts sur 2 VIP -> Fan-Out-on-Read via user_401 / user_402)
	for k := 0; k < 5; k++ {
		addPost(vipTech, "tech", "", "vip_creator", 1.0+float64(k)*3.0,
			600+k*150, 75+k*20, 7000+k*1800, 1, 0, 2, variables.LangFR,
			8500, 0.15, []string{"ia", "devops"}, nil)
		addPost(vipCuisine, "cuisine", "voyage", "vip_creator", 1.2+float64(k)*3.2,
			550+k*130, 65+k*18, 6500+k*1500, 2, 0, 2, variables.LangFR,
			9000, 0.16, []string{"gastronomie", "recette", "voyage"}, nil)
	}

	// 8. SPAMMEUR (12 posts en 12h -> teste TDDGammaAuth, MailboxMaxPostsPerAuthor, FeedMaxPostsPerAuthor)
	for k := 0; k < 12; k++ {
		sp := addPost(spammerAuthor, "actualite", "", "spammer_flood", 0.2+float64(k)*1.0,
			190, 25, 2100, 1, 0, 0, variables.LangFR,
			1800, 0.03, []string{"politique", "economie"}, nil)
		pushMB("hannah", sp)
	}

	// 9. POSTS SIGNALÉS (Anti-Brigading : ReportCount >= 10 et ratio > 1% -> TDDPhiReported = 0.50)
	for k := 0; k < 6; k++ {
		th := defaultThemes[k%len(defaultThemes)]
		addPost(organicByTheme[th.Name][5], th.Name, "", "reported_brigaded", 1.0+float64(k)*0.8,
			450, 60, 1100, 1, 22+k*3, 0, variables.LangFR,
			3500, 0.05, th.Tags[:2], nil)
	}

	// 10. AUTEUR EN QUARANTAINE (5 posts avec gros likes, mais TrustScore=0.25 < 0.40 -> Score global = 0.0)
	for k := 0; k < 5; k++ {
		th := defaultThemes[k%len(defaultThemes)]
		addPost(quarantineAuthor, th.Name, "", "quarantine_shadowban", 0.7+float64(k)*1.0,
			950, 120, 8500, 2, 0, 0, variables.LangFR,
			7000, 0.12, th.Tags[:2], nil)
	}

	// (Les magasins EN et ES sont déjà peuplés à 100% parité avec FR aux étapes 4 & 5 ci-dessus)

	// 12. CONSTRUCTION DES 10 PERSONAS (vecteurs utilisateurs û ∈ R^224 déterministes + TopTags)
	buildUserVec := func(themes []string, prefHour int, engLikes, engComments, engMedia float32) []float32 {
		vec := make([]float32, variables.VectorDimTotal)
		// Bloc Catégoriel [0:128)
		for _, thName := range themes {
			if c, ok := blendedCentroids[thName]; ok {
				for d := 0; d < variables.VectorDimCat; d++ {
					vec[variables.VectorOffCat+d] += c[d]
				}
			}
		}
		// Bloc Temporel [128:152) : gaussienne douce autour de l'heure préférée
		denom := 2.0 * variables.TDDSigmaHours * variables.TDDSigmaHours
		var sumTemp float64
		for h := 0; h < 24; h++ {
			diff := float64(h - prefHour)
			val := math.Exp(-(diff * diff) / denom)
			vec[variables.VectorOffTemp+h] = float32(val)
			sumTemp += val
		}
		if sumTemp > 1e-12 {
			for h := 0; h < 24; h++ {
				vec[variables.VectorOffTemp+h] /= float32(sumTemp)
			}
		}
		// Bloc Engagement [152:160)
		vec[variables.VectorOffEng+2] = engLikes
		vec[variables.VectorOffEng+3] = engComments
		vec[variables.VectorOffEng+6] = engMedia
		vec[variables.VectorOffEng+7] = 0.5
		// Bloc Social [160:224)
		for _, thName := range themes {
			if s, ok := communityCentroids[thName]; ok {
				for d := 0; d < variables.VectorDimSoc; d++ {
					vec[variables.VectorOffSoc+d] += s[d]
				}
			}
		}
		normalizeSliceL2(vec)
		return vec
	}

	ds.Personas = []simPersona{
		{
			ID: 1001, Name: "01. Alice (Tech & Outdoor — 90%FR/10%EN)",
			Description:     "Dev backend & montagne (90% FR / 10% EN par défaut), confiance haute (0.85, LSH), amis + VIP Tech.",
			PreferredThemes: []string{"tech", "voyage"},
			AdjacentThemes:  []string{"gaming", "actualite", "cinema", "musique", "cuisine", "sport"},
			TopTags:         []string{"golang", "rust", "randonnee", "photographie"},
			PreferredHour:   nowUTC.Hour(), ConfidenceScore: 0.85, Lang: variables.LangFR,
			LangWeights:    map[int]float64{variables.LangFR: 0.90, variables.LangEN: 0.10},
			FriendIDs:      map[int64]bool{friendTech.ID: true, friendVoyage.ID: true},
			FollowedVIPIDs: []int64{vipTech.ID},
			MailboxPosts:   mailboxes["alice"],
			UserVec:        buildUserVec([]string{"tech", "voyage"}, nowUTC.Hour(), 0.78, 0.72, 0.40),
		},
		{
			ID: 1002, Name: "02. Bob (Sport & Trail — 100% FR strict)",
			Description:     "Coureur trail/marathon & nutrition (100% FR strict, mono-langue), confiance 0.60, ami Sport.",
			PreferredThemes: []string{"sport"},
			AdjacentThemes:  []string{"voyage", "cuisine"},
			TopTags:         []string{"running", "trail", "marathon", "nutrition"},
			PreferredHour:   (nowUTC.Hour() + 18) % 24, ConfidenceScore: 0.60, Lang: variables.LangFR,
			LangWeights:  nil, // Isolation mono-langue stricte
			FriendIDs:    map[int64]bool{friendSport.ID: true},
			MailboxPosts: mailboxes["bob"],
			UserVec:      buildUserVec([]string{"sport"}, (nowUTC.Hour()+18)%24, 0.70, 0.62, 0.35),
		},
		{
			ID: 1003, Name: "03. Chloé (Cuisine -> Voyage — 85%FR/15%EN)",
			Description:     "Gastronomie & streetfood (85% FR / 15% EN, LSH). Doit voir émerger les ponts Voyage & Sport.",
			PreferredThemes: []string{"cuisine"},
			AdjacentThemes:  []string{"voyage", "sport"},
			TopTags:         []string{"cuisine", "recette", "gastronomie", "streetfood"},
			PreferredHour:   nowUTC.Hour(), ConfidenceScore: 0.78, Lang: variables.LangFR,
			LangWeights:  map[int]float64{variables.LangFR: 0.85, variables.LangEN: 0.15},
			FriendIDs:    map[int64]bool{friendCuisine.ID: true},
			MailboxPosts: mailboxes["chloe"],
			UserVec:      buildUserVec([]string{"cuisine"}, nowUTC.Hour(), 0.80, 0.75, 0.60),
		},
		{
			ID: 1004, Name: "04. David (Gaming -> Cinéma — 60%FR/40%EN)",
			Description:     "Gamer RPG/Indie bilingue (60% FR / 40% EN, LSH). Ponts Cinéma/Tech/Musique + forte part EN.",
			PreferredThemes: []string{"gaming"},
			AdjacentThemes:  []string{"cinema", "tech", "musique"},
			TopTags:         []string{"gaming", "rpg", "indiegame", "streaming"},
			PreferredHour:   (nowUTC.Hour() + 21) % 24, ConfidenceScore: 0.82, Lang: variables.LangFR,
			LangWeights:  map[int]float64{variables.LangFR: 0.60, variables.LangEN: 0.40},
			FriendIDs:    map[int64]bool{friendGaming.ID: true, friendCinema.ID: true},
			MailboxPosts: mailboxes["david"],
			UserVec:      buildUserVec([]string{"gaming"}, (nowUTC.Hour()+21)%24, 0.76, 0.80, 0.50),
		},
		{
			ID: 1005, Name: "05. Emma (Voyage — 50%FR/30%ES/20%EN)",
			Description:     "Voyageuse trilingue (50% FR / 30% ES / 20% EN, LSH). Teste le mixage à 3 langues + ponts Cuisine/Sport.",
			PreferredThemes: []string{"voyage"},
			AdjacentThemes:  []string{"cuisine", "sport", "actualite"},
			TopTags:         []string{"voyage", "thailande", "alpes", "camping", "photographie"},
			PreferredHour:   nowUTC.Hour(), ConfidenceScore: 0.75, Lang: variables.LangFR,
			LangWeights:  map[int]float64{variables.LangFR: 0.50, variables.LangES: 0.30, variables.LangEN: 0.20},
			FriendIDs:    map[int64]bool{friendVoyage.ID: true},
			MailboxPosts: mailboxes["emma"],
			UserVec:      buildUserVec([]string{"voyage"}, nowUTC.Hour(), 0.74, 0.65, 0.70),
		},
		{
			ID: 1006, Name: "06. Farid (Musique — 70%FR/20%EN/10%ES)",
			Description:     "Électro, vinyles & concerts (70% FR / 20% EN / 10% ES). Ponts Cinéma/Gaming/Tech.",
			PreferredThemes: []string{"musique"},
			AdjacentThemes:  []string{"cinema", "gaming", "tech"},
			TopTags:         []string{"musique", "electro", "vinyl", "concert", "bande_son"},
			PreferredHour:   (nowUTC.Hour() + 20) % 24, ConfidenceScore: 0.65, Lang: variables.LangFR,
			LangWeights:  map[int]float64{variables.LangFR: 0.70, variables.LangEN: 0.20, variables.LangES: 0.10},
			FriendIDs:    map[int64]bool{friendMusique.ID: true},
			MailboxPosts: mailboxes["farid"],
			UserVec:      buildUserVec([]string{"musique"}, (nowUTC.Hour()+20)%24, 0.72, 0.68, 0.45),
		},
		{
			ID: 1007, Name: "07. Gabriel (Actu/Science — 80%FR/20%EN)",
			Description:     "Science/climat/économie (80% FR / 20% EN, LSH). Pont naturel vers Tech (IA).",
			PreferredThemes: []string{"actualite"},
			AdjacentThemes:  []string{"tech", "voyage"},
			TopTags:         []string{"science", "climat", "economie", "actualite"},
			PreferredHour:   (nowUTC.Hour() + 8) % 24, ConfidenceScore: 0.72, Lang: variables.LangFR,
			LangWeights:  map[int]float64{variables.LangFR: 0.80, variables.LangEN: 0.20},
			FriendIDs:    map[int64]bool{friendActu.ID: true},
			MailboxPosts: mailboxes["gabriel"],
			UserVec:      buildUserVec([]string{"actualite"}, (nowUTC.Hour()+8)%24, 0.65, 0.82, 0.25),
		},
		{
			ID: 1008, Name: "08. Hannah (Social Heavy — 100% FR strict)",
			Description:     "Mailbox très chargée (8 amis + spammeur 12 posts), 100% FR strict. Teste SocialRatio et anti-spam.",
			PreferredThemes: []string{"cinema"},
			AdjacentThemes:  []string{"gaming", "musique", "tech"},
			TopTags:         []string{"cinema", "film", "critique"},
			PreferredHour:   nowUTC.Hour(), ConfidenceScore: 0.60, Lang: variables.LangFR,
			LangWeights: nil, // Isolation mono-langue stricte
			FriendIDs: map[int64]bool{
				friendTech.ID: true, friendVoyage.ID: true, friendSport.ID: true, friendCuisine.ID: true,
				friendGaming.ID: true, friendMusique.ID: true, friendCinema.ID: true, friendActu.ID: true,
			},
			MailboxPosts: mailboxes["hannah"],
			UserVec:      buildUserVec([]string{"cinema"}, nowUTC.Hour(), 0.70, 0.78, 0.40),
		},
		{
			ID: 1009, Name: "09. Inès (Cold Start — 90%FR/10%EN)",
			Description:     "Nouvelle utilisatrice sans TopTags ni amis (jauge initiale par défaut 90% FR / 10% EN).",
			PreferredThemes: nil,
			AdjacentThemes:  nil,
			TopTags:         nil,
			PreferredHour:   nowUTC.Hour(), ConfidenceScore: 0.20, Lang: variables.LangFR,
			LangWeights: map[int]float64{variables.LangFR: 0.90, variables.LangEN: 0.10},
			FriendIDs:   map[int64]bool{},
			UserVec:     buildUserVec([]string{"actualite", "cinema"}, nowUTC.Hour(), 0.55, 0.50, 0.20),
		},
		{
			ID: 1010, Name: "10. Julien (VIP & Niche — 70%FR/30%ES)",
			Description:     "Tags de niche (boulangerie, guitare) + 2 VIP suivis, profil bilingue 70% FR / 30% ES.",
			PreferredThemes: []string{"cuisine", "musique"},
			AdjacentThemes:  []string{"voyage", "sport", "cinema", "gaming", "tech"},
			TopTags:         []string{"boulangerie", "guitare"},
			PreferredHour:   nowUTC.Hour(), ConfidenceScore: 0.50, Lang: variables.LangFR,
			LangWeights:    map[int]float64{variables.LangFR: 0.70, variables.LangES: 0.30},
			FriendIDs:      map[int64]bool{},
			FollowedVIPIDs: []int64{vipTech.ID, vipCuisine.ID},
			UserVec:        buildUserVec([]string{"cuisine", "musique"}, nowUTC.Hour(), 0.68, 0.64, 0.50),
		},
	}

	return ds
}

func normalizeSliceL2(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum < 1e-12 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}

func cosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0.0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		normA += float64(a[i]) * float64(a[i])
		normB += float64(b[i]) * float64(b[i])
	}
	denom := math.Sqrt(normA * normB)
	if denom < 1e-12 {
		return 0.0
	}
	return dot / denom
}

func buildUserLite(a simAuthor) lite_models.UserLiteRequest {
	return lite_models.UserLiteRequest{
		ID:         a.ID,
		Username:   a.Username,
		Grade:      a.Grade,
		TrustScore: a.TrustScore,
	}
}
