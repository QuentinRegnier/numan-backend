package redis

import (
	"context"

	goredis "github.com/redis/go-redis/v9"
)

type purgeOpKind uint8

const (
	purgeOpZRem purgeOpKind = iota
	purgeOpSRem
	purgeOpHDel
)

type purgeMemberOp struct {
	kind   purgeOpKind
	key    string
	member string
}

type purgeClientGroup struct {
	client     goredis.UniversalClient
	unlinkKeys []string
	memberOps  []purgeMemberOp
}

// PurgeBatch regroupe des suppressions/évictions Redis par client sous-jacent afin de
// les exécuter en un seul aller-retour réseau (UNLINK multi-clés + Pipeline) au lieu de N appels unitaires.
type PurgeBatch struct {
	groups []purgeClientGroup
}

// NewPurgeBatch initialise un lot d'évictions Redis pré-dimensionné.
func NewPurgeBatch() *PurgeBatch {
	return &PurgeBatch{
		groups: make([]purgeClientGroup, 0, 3),
	}
}

func (b *PurgeBatch) groupFor(c *Collection) *purgeClientGroup {
	if !c.IsReady() {
		return nil
	}
	for i := range b.groups {
		if b.groups[i].client == c.client {
			return &b.groups[i]
		}
	}
	b.groups = append(b.groups, purgeClientGroup{
		client:     c.client,
		unlinkKeys: make([]string, 0, 16),
	})
	return &b.groups[len(b.groups)-1]
}

// UnlinkInt64 ajoute une clé "prefix:id" au lot d'éviction non-bloquante UNLINK.
func (b *PurgeBatch) UnlinkInt64(c *Collection, id int64) {
	g := b.groupFor(c)
	if g == nil {
		return
	}
	g.unlinkKeys = append(g.unlinkKeys, c.KeyInt64(id))
}

// UnlinkString ajoute une clé "prefix:id" (chaîne) au lot d'éviction non-bloquante UNLINK.
func (b *PurgeBatch) UnlinkString(c *Collection, id string) {
	g := b.groupFor(c)
	if g == nil {
		return
	}
	g.unlinkKeys = append(g.unlinkKeys, c.Prefix+":"+id)
}

// ZRem ajoute une commande ZREM au pipeline du client de la collection.
func (b *PurgeBatch) ZRem(c *Collection, key any, member string) {
	g := b.groupFor(c)
	if g == nil {
		return
	}
	g.memberOps = append(g.memberOps, purgeMemberOp{
		kind:   purgeOpZRem,
		key:    c.Key(key),
		member: member,
	})
}

// SRem ajoute une commande SREM au pipeline du client de la collection.
func (b *PurgeBatch) SRem(c *Collection, key any, member string) {
	g := b.groupFor(c)
	if g == nil {
		return
	}
	g.memberOps = append(g.memberOps, purgeMemberOp{
		kind:   purgeOpSRem,
		key:    c.Key(key),
		member: member,
	})
}

// HDel ajoute une commande HDEL au pipeline du client de la collection.
func (b *PurgeBatch) HDel(c *Collection, key any, field string) {
	g := b.groupFor(c)
	if g == nil {
		return
	}
	g.memberOps = append(g.memberOps, purgeMemberOp{
		kind:   purgeOpHDel,
		key:    c.Key(key),
		member: field,
	})
}

// Exec exécute chaque groupe client en un seul Pipeline (UNLINK multi-clés + ZREM/SREM/HDEL)
// et retourne le nombre d'opérations en échec ainsi que la première erreur rencontrée.
func (b *PurgeBatch) Exec(ctx context.Context) (int, error) {
	var failed int
	var firstErr error

	for i := range b.groups {
		g := &b.groups[i]
		if len(g.unlinkKeys) == 0 && len(g.memberOps) == 0 {
			continue
		}

		// Fast-path: uniquement un UNLINK multi-clés, sans pipeline supplémentaire
		if len(g.memberOps) == 0 {
			if err := g.client.Unlink(ctx, g.unlinkKeys...).Err(); err != nil {
				failed++
				if firstErr == nil {
					firstErr = err
				}
			}
			continue
		}

		pipe := g.client.Pipeline()
		if len(g.unlinkKeys) > 0 {
			pipe.Unlink(ctx, g.unlinkKeys...)
		}
		for _, op := range g.memberOps {
			switch op.kind {
			case purgeOpZRem:
				pipe.ZRem(ctx, op.key, op.member)
			case purgeOpSRem:
				pipe.SRem(ctx, op.key, op.member)
			case purgeOpHDel:
				pipe.HDel(ctx, op.key, op.member)
			}
		}
		cmds, err := pipe.Exec(ctx)
		if err != nil {
			for _, cmd := range cmds {
				if cmdErr := cmd.Err(); cmdErr != nil {
					failed++
					if firstErr == nil {
						firstErr = cmdErr
					}
				}
			}
			if failed == 0 {
				failed++
				firstErr = err
			}
		}
	}

	return failed, firstErr
}
