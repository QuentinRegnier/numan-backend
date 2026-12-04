package mongo

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// UpdateForTest exports the private update method for package mongo_test.
func (c *Collection) UpdateForTest(filter, updateDoc map[string]any) error {
	return c.update(filter, updateDoc)
}

// ValidateForTest exports the private validate method for package mongo_test.
func (c *Collection) ValidateForTest(doc map[string]any, isUpdate bool) error {
	return c.validate(doc, isUpdate)
}

// Redis2MongoForTest exports the private redis2Mongo helper for package mongo_test.
func Redis2MongoForTest(entity redis.EntityType) (*Collection, error) {
	return redis2Mongo(entity)
}
