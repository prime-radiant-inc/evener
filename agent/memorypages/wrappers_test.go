package memorypages

import (
	"context"

	"primeradiant.com/evener/agent/execenv"
)

func moveLegacyMemoryIndex(env *execenv.LocalExecutionEnvironment, root, legacy string, raw []byte, backup string) error {
	return moveLegacyMemoryIndexCtx(context.Background(), env, root, legacy, raw, backup)
}

func backUpMemoryIndex(env *execenv.LocalExecutionEnvironment, root string, raw []byte, backup string) error {
	return backUpMemoryIndexCtx(context.Background(), env, root, raw, backup)
}

func removeMigratedMemoryIndex(env *execenv.LocalExecutionEnvironment, root, legacy string, raw []byte) error {
	return removeMigratedMemoryIndexCtx(context.Background(), env, root, legacy, raw)
}

func migrateMemoryScope(env *execenv.LocalExecutionEnvironment) error {
	return MigrateScopeCtx(context.Background(), env)
}

func migrateLegacyMemoryIndexes(env *execenv.LocalExecutionEnvironment, legacies []string) error {
	return migrateLegacyMemoryIndexesCtx(context.Background(), env, legacies)
}
