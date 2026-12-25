package test

import (
	"fmt"
	"math"
	"math/rand"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// StressDatasetConfig controls the deterministic volume of a generated stress dataset.
// Every default exceeds standard pagination/batch limits (typically 20–50) by 4x–10x
// so that pagination, slicing, and batch-fetching paths are genuinely stressed.
type StressDatasetConfig struct {
	Seed              int64
	UserCount         int
	PostCount         int
	HotPostComments   int
	HotPostLikes      int
	ConversationCount int
	MegaConvMembers   int
	MegaConvBanned    int
	MegaConvMuted     int
	MegaConvRequests  int
	MegaConvMessages  int
	HotMsgReactions   int
	RelationCount     int
	NotificationCount int
	POICount          int
	HotPOIReviews     int
	ArticleCount      int
	SyncDeltaCount    int
}

// DefaultStressDatasetConfig returns a high-volume, realistic social-network configuration.
func DefaultStressDatasetConfig() StressDatasetConfig {
	return StressDatasetConfig{
		Seed:              424242,
		UserCount:         500,
		PostCount:         500,
		HotPostComments:   200,
		HotPostLikes:      200,
		ConversationCount: 120,
		MegaConvMembers:   500,
		MegaConvBanned:    100,
		MegaConvMuted:     60,
		MegaConvRequests:  60,
		MegaConvMessages:  300,
		HotMsgReactions:   120,
		RelationCount:     250,
		NotificationCount: 200,
		POICount:          200,
		HotPOIReviews:     100,
		ArticleCount:      100,
		SyncDeltaCount:    250,
	}
}

// StressTheme groups coherent hashtags and realistic sample phrases.
type StressTheme struct {
	Name    string
	Tags    []string
	Phrases []string
}

var defaultStressThemes = []StressTheme{
	{
		Name:    "voyage",
		Tags:    []string{"voyage", "alpes", "randonnee", "montagne", "nature"},
		Phrases: []string{"Lever de soleil au sommet", "Traversée des Alpes en bivouac", "Découverte d'un refuge caché"},
	},
	{
		Name:    "tech",
		Tags:    []string{"tech", "golang", "backend", "distributed", "perf"},
		Phrases: []string{"Optimisation du pipeline L1/L2/L3", "Benchmark d'un cluster Go 1.25", "Retour d'expérience sur Redis volatile-lfu"},
	},
	{
		Name:    "cuisine",
		Tags:    []string{"cuisine", "gastronomie", "recette", "terroir", "boulangerie"},
		Phrases: []string{"Pain au levain cuisson cocotte", "Recette express de risotto aux cèpes", "Marché matinal de producteurs"},
	},
	{
		Name:    "sport",
		Tags:    []string{"sport", "trail", "running", "velo", "fitness"},
		Phrases: []string{"Sortie longue 25km dénivelé positif", "Préparation semi-marathon", "Séance fractionné sur piste"},
	},
	{
		Name:    "culture",
		Tags:    []string{"cinema", "musique", "photo", "art", "lecture"},
		Phrases: []string{"Exposition argentique au centre d'art", "Critique du dernier festival", "Playlist acoustique nocturne"},
	},
	{
		Name:    "science",
		Tags:    []string{"science", "espace", "astronomie", "climat", "ia"},
		Phrases: []string{"Observation des Perséides cette nuit", "Nouvelles données satellitaires", "Analyse des modèles de diffusion"},
	},
}

// StressUser combines a realistic UserLiteRequest with persona metadata and a 224D vector.
type StressUser struct {
	Lite       lite_models.UserLiteRequest
	Email      string
	Lang       int
	RoleLabel  string // "owner", "friend", "vip", "certified", "moderator", "admin", "spammer", "standard"
	Vector224D []float32
}

// StressLike represents a deterministic like event on a post or comment.
type StressLike struct {
	ID         int64
	TargetType int
	TargetID   int64
	UserID     int64
	CreatedAt  time.Time
}

// StressRelation represents a deterministic directed social edge.
type StressRelation struct {
	ID        int64
	SenderID  int64
	TargetID  int64
	State     int
	CreatedAt int64
}

// StressDataset is a complete, interconnected, deterministic social-network dataset
// shared across Redis (L1), MongoDB (L2), and PostgreSQL (L3) stress benchmarks.
type StressDataset struct {
	Config        StressDatasetConfig
	NowMs         int64
	NowTime       time.Time
	PrimaryUserID int64 // Actor performing requests (ID = 1001)
	HotPostID     int64 // Flagship post with 200 comments + 200 likes (ID = 50001)
	MegaConvID    int64 // Flagship community/group with 500 members + 100 banned + 300 messages (ID = 70001)
	HotMessageID  int64 // Flagship message with 120 reactions (ID = 900001)
	HotPOIID      int64 // Flagship POI with 100 reviews (ID = 80001)
	HotArticleID  int64 // Flagship article (ID = 60001)

	Users         []StressUser
	Posts         []post_models.PostPayload
	HotComments   []comment_models.CommentPayload
	HotLikes      []StressLike
	Conversations []conversation_models.ConversationPayload
	MegaMembers   []member_models.MemberPayload
	MegaBanned    []member_models.MemberPayload
	MegaMuted     []member_models.MemberPayload
	MegaRequests  []member_models.MemberPayload
	MegaMessages  []message_models.MessagePayload
	HotReactions  []message_models.MessageReactionPayload
	Followers     []StressRelation
	Friends       []StressRelation
	Blocked       []StressRelation
	Notifications []notification_models.NotificationPayload
	POIs          []map_models.POIPayload
	HotPOIReviews []map_models.POIReviewPayload
	Articles      []article_models.ArticlePayload
	SyncDeltaIDs  []int64
}

// NewStressDataset generates a deterministic, realistic, interconnected dataset.
func NewStressDataset(cfg StressDatasetConfig) *StressDataset {
	rng := rand.New(rand.NewSource(cfg.Seed))
	nowTime := time.Now().UTC().Truncate(time.Second)
	nowMs := domain.TimeToMillis(nowTime)

	ds := &StressDataset{
		Config:        cfg,
		NowMs:         nowMs,
		NowTime:       nowTime,
		PrimaryUserID: 1001,
		HotPostID:     50001,
		MegaConvID:    70001,
		HotMessageID:  900001,
		HotPOIID:      80001,
		HotArticleID:  60001,
	}

	ds.generateUsers(rng)
	ds.generateRelations()
	ds.generatePosts(rng)
	ds.generateHotCommentsAndLikes(rng)
	ds.generateConversationsAndMembers(rng)
	ds.generateMessagesAndReactions(rng)
	ds.generateNotifications(rng)
	ds.generatePOIsAndReviews(rng)
	ds.generateArticles()
	ds.generateSyncDeltas()

	return ds
}

func normalizedUnitVector(rng *rand.Rand, dim int) []float32 {
	v := make([]float32, dim)
	var normSq float64
	for i := 0; i < dim; i++ {
		val := rng.NormFloat64()
		v[i] = float32(val)
		normSq += val * val
	}
	inv := float32(1.0 / math.Sqrt(normSq+1e-9))
	for i := range v {
		v[i] *= inv
	}
	return v
}

func (ds *StressDataset) generateUsers(rng *rand.Rand) {
	n := ds.Config.UserCount
	if n < 10 {
		n = 10
	}
	ds.Users = make([]StressUser, 0, n)
	langs := []int{variables.LangFR, variables.LangEN, variables.LangES, variables.LangDE}
	for i := 0; i < n; i++ {
		uid := ds.PrimaryUserID + int64(i)
		grade := variables.UserGradeUser
		trust := 0.72 + rng.Float64()*0.25
		roleLabel := "standard"
		switch {
		case i == 0:
			roleLabel = "owner"
			grade = variables.UserGradeCertified
			trust = 0.98
		case i%50 == 1:
			roleLabel = "admin"
			grade = variables.UserGradeAdmin
			trust = 0.99
		case i%25 == 2:
			roleLabel = "moderator"
			grade = variables.UserGradeModerator
			trust = 0.95
		case i%10 == 3:
			roleLabel = "certified"
			grade = variables.UserGradeCertified
			trust = 0.92
		case i%20 == 4:
			roleLabel = "spammer"
			trust = 0.15 + rng.Float64()*0.15
		}
		theme := defaultStressThemes[i%len(defaultStressThemes)]
		ds.Users = append(ds.Users, StressUser{
			Lite: lite_models.UserLiteRequest{
				ID:               uid,
				Username:         fmt.Sprintf("user_%s_%d", roleLabel, uid),
				FirstName:        fmt.Sprintf("First%d", i),
				LastName:         fmt.Sprintf("Last%d", i),
				ProfilePictureID: int64(300000 + i),
				Bio:              fmt.Sprintf("Passionné de %s #%s #%s", theme.Name, theme.Tags[0], theme.Tags[1]),
				Grade:            grade,
				TrustScore:       math.Round(trust*100) / 100,
			},
			Email:      fmt.Sprintf("user_%d@numan.bench.local", uid),
			Lang:       langs[i%len(langs)],
			RoleLabel:  roleLabel,
			Vector224D: normalizedUnitVector(rng, 224),
		})
	}
}

func (ds *StressDataset) generateRelations() {
	n := ds.Config.RelationCount
	ds.Followers = make([]StressRelation, 0, n)
	ds.Friends = make([]StressRelation, 0, n)
	ds.Blocked = make([]StressRelation, 0, n)
	for i := 0; i < n; i++ {
		peerID := ds.PrimaryUserID + 1 + int64(i%max(1, len(ds.Users)-1))
		ts := ds.NowMs - int64(i*1000)
		ds.Followers = append(ds.Followers, StressRelation{
			ID:        int64(400001 + i),
			SenderID:  peerID,
			TargetID:  ds.PrimaryUserID,
			State:     variables.RelationStateFollow,
			CreatedAt: ts,
		})
		ds.Friends = append(ds.Friends, StressRelation{
			ID:        int64(410001 + i),
			SenderID:  ds.PrimaryUserID,
			TargetID:  peerID,
			State:     variables.RelationStateFriend,
			CreatedAt: ts,
		})
		ds.Blocked = append(ds.Blocked, StressRelation{
			ID:        int64(420001 + i),
			SenderID:  ds.PrimaryUserID,
			TargetID:  ds.PrimaryUserID + 200 + int64(i%max(1, len(ds.Users)-200)),
			State:     variables.RelationStateBlocked,
			CreatedAt: ts,
		})
	}
}

func (ds *StressDataset) generatePosts(rng *rand.Rand) {
	n := ds.Config.PostCount
	ds.Posts = make([]post_models.PostPayload, 0, n)
	for i := 0; i < n; i++ {
		pid := ds.HotPostID + int64(i)
		author := ds.Users[i%len(ds.Users)]
		theme := defaultStressThemes[i%len(defaultStressThemes)]
		bridge := defaultStressThemes[(i+1)%len(defaultStressThemes)]
		phrase := theme.Phrases[i%len(theme.Phrases)]
		ts := ds.NowMs - int64(i*60_000)
		likeCount := 10 + rng.Intn(400)
		commentCount := 2 + rng.Intn(50)
		if i == 0 {
			likeCount = ds.Config.HotPostLikes
			commentCount = ds.Config.HotPostComments
		}
		ds.Posts = append(ds.Posts, post_models.PostPayload{
			ID:               pid,
			UserID:           author.Lite.ID,
			Content:          fmt.Sprintf("%s — #%s #%s #%s (post %d)", phrase, theme.Tags[0], theme.Tags[1], bridge.Tags[0], pid),
			Hashtags:         []string{theme.Tags[0], theme.Tags[1], bridge.Tags[0]},
			IndirectHashtags: []string{theme.Tags[2], bridge.Tags[1]},
			Identifiers:      []int64{},
			MediaIDs:         []int64{int64(500000 + i)},
			Visibility:       variables.PostVisibilityAll,
			PriorityLevel:    i % 3,
			CreatedAt:        ts,
			UpdatedAt:        ts,
			LikeCount:        likeCount,
			CommentCount:     commentCount,
			ViewCount:        likeCount * 12,
			ReportCount:      0,
			HasMedia:         i%2 == 0,
			Lang:             author.Lang,
			RepostCount:      rng.Intn(40),
		})
	}
}

func (ds *StressDataset) generateHotCommentsAndLikes(rng *rand.Rand) {
	ds.HotComments = make([]comment_models.CommentPayload, 0, ds.Config.HotPostComments)
	for i := 0; i < ds.Config.HotPostComments; i++ {
		u := ds.Users[(i+1)%len(ds.Users)]
		ts := ds.NowTime.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
		ds.HotComments = append(ds.HotComments, comment_models.CommentPayload{
			ID:         int64(600001 + i),
			PostID:     ds.HotPostID,
			UserID:     u.Lite.ID,
			Content:    fmt.Sprintf("Commentaire détaillé #%d sur le post phare par %s", i+1, u.Lite.Username),
			Visibility: 0,
			LikeCount:  rng.Intn(50),
			Score:      100 - (i % 100),
			CreatedAt:  ts,
			UpdatedAt:  ts,
		})
	}

	ds.HotLikes = make([]StressLike, 0, ds.Config.HotPostLikes)
	for i := 0; i < ds.Config.HotPostLikes; i++ {
		u := ds.Users[(i+1)%len(ds.Users)]
		ds.HotLikes = append(ds.HotLikes, StressLike{
			ID:         int64(700001 + i),
			TargetType: 0,
			TargetID:   ds.HotPostID,
			UserID:     u.Lite.ID,
			CreatedAt:  ds.NowTime.Add(-time.Duration(i) * time.Second),
		})
	}
}

func (ds *StressDataset) generateConversationsAndMembers(rng *rand.Rand) {
	n := ds.Config.ConversationCount
	ds.Conversations = make([]conversation_models.ConversationPayload, 0, n)
	for i := 0; i < n; i++ {
		cid := ds.MegaConvID + int64(i)
		ts := ds.NowMs - int64(i*5000)
		convType := variables.ConversationTypeGroup
		if i == 0 || i%5 == 0 {
			convType = variables.ConversationTypeCommunityPub
		}
		theme := defaultStressThemes[i%len(defaultStressThemes)]
		ds.Conversations = append(ds.Conversations, conversation_models.ConversationPayload{
			ID:            cid,
			Type:          convType,
			Title:         fmt.Sprintf("Communauté %s #%d", theme.Name, i+1),
			Description:   fmt.Sprintf("Espace de discussion dédié à %s (#%s)", theme.Name, theme.Tags[0]),
			AvatarID:      int64(350000 + i),
			LastMessageID: ds.HotMessageID + int64(i),
			State:         variables.ConversationStateActive,
			Settings:      conversation_models.ConversationSettings{AddMemberPermission: true},
			Lang:          "fr",
			CreatedAt:     ts,
			UpdatedAt:     ts,
		})
	}

	convType := ds.Conversations[0].Type
	defaultSettings := member_models.DefaultMemberSettings(convType)

	ds.MegaMembers = make([]member_models.MemberPayload, 0, ds.Config.MegaConvMembers)
	for i := 0; i < ds.Config.MegaConvMembers; i++ {
		uid := ds.PrimaryUserID + int64(i)
		role := variables.MemberRoleNormal
		if i == 0 {
			role = variables.MemberRoleOwner
		} else if i <= 5 {
			role = variables.MemberRoleAdmin
		}
		ts := ds.NowMs - int64(i*1000)
		ds.MegaMembers = append(ds.MegaMembers, member_models.MemberPayload{
			ID:             ds.MegaConvID*1000 + int64(i+1),
			ConversationID: ds.MegaConvID,
			UserID:         uid,
			Role:           role,
			Settings:       defaultSettings,
			JoinedAt:       ts,
			UnreadCount:    rng.Intn(12),
			CreatedAt:      ts,
			UpdatedAt:      ts,
		})
	}

	ds.MegaBanned = make([]member_models.MemberPayload, 0, ds.Config.MegaConvBanned)
	for i := 0; i < ds.Config.MegaConvBanned; i++ {
		uid := int64(50001 + i)
		ts := ds.NowMs - int64(i*1000)
		ds.MegaBanned = append(ds.MegaBanned, member_models.MemberPayload{
			ID:             int64(810000 + i),
			ConversationID: ds.MegaConvID,
			UserID:         uid,
			Role:           variables.MemberRoleBanned,
			Settings:       defaultSettings,
			JoinedAt:       ts,
			CreatedAt:      ts,
			UpdatedAt:      ts,
		})
	}

	ds.MegaMuted = make([]member_models.MemberPayload, 0, ds.Config.MegaConvMuted)
	for i := 0; i < ds.Config.MegaConvMuted; i++ {
		uid := int64(51001 + i)
		ts := ds.NowMs - int64(i*1000)
		mutedSettings := defaultSettings
		ds.MegaMuted = append(ds.MegaMuted, member_models.MemberPayload{
			ID:             int64(820000 + i),
			ConversationID: ds.MegaConvID,
			UserID:         uid,
			Role:           variables.MemberRoleNormal,
			Settings:       mutedSettings,
			JoinedAt:       ts,
			CreatedAt:      ts,
			UpdatedAt:      ts,
		})
	}

	ds.MegaRequests = make([]member_models.MemberPayload, 0, ds.Config.MegaConvRequests)
	for i := 0; i < ds.Config.MegaConvRequests; i++ {
		uid := int64(52001 + i)
		ts := ds.NowMs - int64(i*1000)
		ds.MegaRequests = append(ds.MegaRequests, member_models.MemberPayload{
			ID:             int64(830000 + i),
			ConversationID: ds.MegaConvID,
			UserID:         uid,
			Role:           variables.MemberRolePending,
			Settings:       defaultSettings,
			JoinedAt:       ts,
			CreatedAt:      ts,
			UpdatedAt:      ts,
		})
	}
}

func (ds *StressDataset) generateMessagesAndReactions(rng *rand.Rand) {
	ds.MegaMessages = make([]message_models.MessagePayload, 0, ds.Config.MegaConvMessages)
	for i := 0; i < ds.Config.MegaConvMessages; i++ {
		mid := ds.HotMessageID + int64(i)
		sender := ds.Users[i%len(ds.Users)]
		ts := ds.NowMs - int64((ds.Config.MegaConvMessages-i)*1000)
		ds.MegaMessages = append(ds.MegaMessages, message_models.MessagePayload{
			ID:             mid,
			ConversationID: ds.MegaConvID,
			SenderID:       sender.Lite.ID,
			MessageType:    variables.MessageTypeText,
			Content:        fmt.Sprintf("Message de stress #%d dans la méga-conversation (%s)", i+1, sender.Lite.Username),
			CreatedAt:      ts,
			UpdatedAt:      ts,
		})
	}

	emojis := []string{"❤️", "🔥", "👍", "😂", "🚀", "👏"}
	ds.HotReactions = make([]message_models.MessageReactionPayload, 0, ds.Config.HotMsgReactions)
	for i := 0; i < ds.Config.HotMsgReactions; i++ {
		u := ds.Users[(i+1)%len(ds.Users)]
		ds.HotReactions = append(ds.HotReactions, message_models.MessageReactionPayload{
			ID:        int64(950001 + i),
			MessageID: ds.HotMessageID,
			UserID:    u.Lite.ID,
			Reaction:  emojis[rng.Intn(len(emojis))],
			CreatedAt: ds.NowMs - int64(i*500),
		})
	}
}

func (ds *StressDataset) generateNotifications(rng *rand.Rand) {
	types := []string{"post_like", "new_follower", "new_message", "new_comment", "repost"}
	ds.Notifications = make([]notification_models.NotificationPayload, 0, ds.Config.NotificationCount)
	for i := 0; i < ds.Config.NotificationCount; i++ {
		actor := ds.Users[(i+1)%len(ds.Users)]
		ds.Notifications = append(ds.Notifications, notification_models.NotificationPayload{
			ID:        int64(200001 + i),
			UserID:    ds.PrimaryUserID,
			ActorID:   actor.Lite.ID,
			Type:      types[i%len(types)],
			TargetID:  ds.HotPostID + int64(rng.Intn(max(1, len(ds.Posts)))),
			IsRead:    i%4 == 0,
			CreatedAt: ds.NowMs - int64(i*2000),
		})
	}
}

func (ds *StressDataset) generatePOIsAndReviews(rng *rand.Rand) {
	ds.POIs = make([]map_models.POIPayload, 0, ds.Config.POICount)
	for i := 0; i < ds.Config.POICount; i++ {
		pid := ds.HotPOIID + int64(i)
		ds.POIs = append(ds.POIs, map_models.POIPayload{
			ID:          pid,
			Type:        int16(1 + (i % 5)),
			Title:       fmt.Sprintf("Spot Numan #%d", i+1),
			Description: fmt.Sprintf("Point d'intérêt communautaire vérifié #%d", i+1),
			Latitude:    48.80 + rng.Float64()*0.15,
			Longitude:   2.25 + rng.Float64()*0.20,
			Address:     fmt.Sprintf("%d Rue de la Performance, Paris", 1+i),
		})
	}

	ds.HotPOIReviews = make([]map_models.POIReviewPayload, 0, ds.Config.HotPOIReviews)
	for i := 0; i < ds.Config.HotPOIReviews; i++ {
		u := ds.Users[(i+1)%len(ds.Users)]
		ts := ds.NowMs - int64(i*3600_000)
		ds.HotPOIReviews = append(ds.HotPOIReviews, map_models.POIReviewPayload{
			ID:         int64(850001 + i),
			POIID:      ds.HotPOIID,
			UserID:     u.Lite.ID,
			Rating:     int8(3 + (i % 3)),
			Content:    fmt.Sprintf("Super endroit testé en conditions réelles (#%d)", i+1),
			Visibility: 0,
			CreatedAt:  ts,
			UpdatedAt:  ts,
		})
	}
}

func (ds *StressDataset) generateArticles() {
	ds.Articles = make([]article_models.ArticlePayload, 0, ds.Config.ArticleCount)
	for i := 0; i < ds.Config.ArticleCount; i++ {
		aid := ds.HotArticleID + int64(i)
		theme := defaultStressThemes[i%len(defaultStressThemes)]
		ds.Articles = append(ds.Articles, article_models.ArticlePayload{
			ID:              aid,
			Title:           fmt.Sprintf("Dossier complet %s #%d", theme.Name, i+1),
			Summary:         fmt.Sprintf("Analyse approfondie autour de %s et #%s", theme.Name, theme.Tags[0]),
			CoverMediaID:    int64(610000 + i),
			MarkdownMediaID: int64(620000 + i),
		})
	}
}

func (ds *StressDataset) generateSyncDeltas() {
	ds.SyncDeltaIDs = make([]int64, 0, ds.Config.SyncDeltaCount)
	for i := 0; i < ds.Config.SyncDeltaCount; i++ {
		ds.SyncDeltaIDs = append(ds.SyncDeltaIDs, ds.MegaConvID+int64(i))
	}
}
