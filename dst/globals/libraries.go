package globals

// LibraryVars is the default Config.Vars: variables of the standard library
// and of dependencies that carry one process's state, chosen by reading the
// code, with the reason for each. Everything else there keeps one copy: tables
// that never change after init, free lists whose entries are reset before use,
// and caches that hold the same value for every process.
func LibraryVars() map[string]string {
	out := map[string]string{}
	for _, g := range libraryVars {
		for _, v := range g.vars {
			out[g.path+"."+v] = g.why
		}
	}
	return out
}

var libraryVars = []struct {
	path, why string
	vars      []string
}{
	{"os", "argument vector, standard files or working directory", []string{"Args", "Stdin", "Stdout", "Stderr", "getwdCache"}},
	{"flag", "holds the process's flags", []string{"CommandLine", "Usage"}},
	{"log", "default logger; its lock is held across the write", []string{"std"}},
	{"log/slog", "default logger or its level", []string{"defaultLogger", "logLoggerLevel"}},
	{"net/http", "connection pool; a client without a Transport uses it", []string{"DefaultTransport", "DefaultClient"}},
	{"net/http", "routes registered by the process", []string{"DefaultServeMux", "defaultServeMux"}},
	{"net/http", "proxy settings read once from the environment", []string{"envProxyOnce", "envProxyFuncValue"}},
	// Values read from files on first use: without this, the first node of a
	// run makes system calls that later nodes do not.
	{"mime", "read from files on first use", []string{"once", "mimeTypes", "mimeTypesLower", "extensions", "extensionsMu"}},
	{"os/user", "read from files on first use", []string{"cache"}},
	{"database/sql", "drivers register from their init functions, once in each process", []string{"drivers", "driversMu"}},

	// SQLite keeps POSIX record locks, which belong to a process and an inode,
	// in a list of the files the process has open. It believes that list
	// rather than the kernel.
	{"modernc.org/sqlite/lib", "open files, their locks and their shared WAL index", []string{"_inodeList", "_unixBigLock"}},
	{"modernc.org/sqlite/lib", "static mutexes; a process may die holding one", []string{"_staticMutexes", "mu"}},
	{"modernc.org/sqlite/lib", "configuration, start-up progress and the methods installed by it", []string{"_sqlite3Config", "_sqlite3Hooks", "_sqlite3Autoext"}},
	{"modernc.org/sqlite/lib", "linked into the list of file systems at start-up", []string{"_vfsList", "_aVfs", "_memdb_vfs"}},
	{"modernc.org/sqlite/lib", "list of open in-memory databases", []string{"_memdb_g"}},
	{"modernc.org/sqlite/lib", "function table; the definitions are its links", []string{"_sqlite3BuiltinFunctions", "_aBuiltinFunc", "_aDateTimeFuncs", "_aAlterTableFuncs", "_aWindowFuncs", "_aJsonFunc"}},
	{"modernc.org/sqlite/lib", "memory limits, page cache and usage counters", []string{"_mem0", "_pcache1_g", "_sqlite3Stat"}},
	{"modernc.org/sqlite/lib", "random numbers, seeded once in each process", []string{"_sqlite3Prng", "_sqlite3SavedPrng", "_randomnessPid"}},
	{"modernc.org/sqlite/lib", "lists of connections", []string{"_sqlite3SharedCacheList", "_sqlite3BlockedList"}},
	{"modernc.org/sqlite/lib", "directory for temporary files, from the environment or a pragma", []string{"_azTempDirs", "Xsqlite3_temp_directory", "Xsqlite3_data_directory"}},
	{"modernc.org/sqlite", "registered functions, hooks and virtual tables, keyed by addresses in the process's memory", []string{"d", "xPreUpdateHandlers", "xCommitHandlers", "xRollbackHandlers", "xFuncs", "xAggregateFactories", "xAggregateContext", "xCollations", "vtabModules", "nativeModules", "vtabTables", "vtabCursors"}},

	{"modernc.org/libc", "heap; a process may die in the middle of a change to it", []string{"allocator", "allocatorMu"}},
	{"modernc.org/libc", "threads and what they wait for", []string{"tid", "tlsRegistryMu", "tlsByTID", "threadNames", "lockParkMu", "lockParked", "conds", "barriers"}},
	{"modernc.org/libc", "thread-local storage keys", []string{"pthreadKeysMutex", "pthreadKeyDestructors"}},
	{"modernc.org/libc", "functions to run at exit", []string{"atExit", "atExitMu", "atExitHandlers", "atExitHandlersMu"}},
	{"modernc.org/libc", "environment, copied once in each process", []string{"__ccgo_environOnce", "Xenviron", "_oldenv", "_env_alloced", "_env_alloced_n"}},
	{"modernc.org/libc", "time zone, from the environment and files", []string{"_std_name", "_dst_name", "_dst_off", "_r0", "_r12", "_zi", "_trans", "_index", "_types", "_abbrevs", "_abbrevs_end", "_map_size", "_old_tz_buf", "_old_tz", "_old_tz_size", "_lock5", "Xtimezone", "Xdaylight", "Xtzname", "_tm1"}},
	{"modernc.org/libc", "random number states", []string{"randomData", "randomDataMu"}},

	{"modernc.org/libquickjs", "class numbers, given out on first use under a lock", []string{"_js_class_id_alloc", "_js_class_id_mutex", "_js_std_file_class_id", "_js_worker_class_id"}},
	{"modernc.org/libquickjs", "waiting threads, signals and event loop hooks", []string{"_js_atomics_mutex", "_js_atomics_waiter_list", "_os_pending_signals", "_os_poll_func", "_js_worker_new_context_func"}},
	{"modernc.org/quickjs", "callbacks and module loaders of the process's interpreters", []string{"staticMagic", "goFuncsMu", "goFuncs", "freeMagic", "customLoadersMu", "customLoaders", "callbackClassID", "initCallbackClassID"}},
	{"modernc.org/quickjs", "start of the process, from which scripts measure time", []string{"monotonicBase"}},

	{"github.com/oklog/ulid/v2", "random sequence, seeded with the start time, that successive identifiers continue", []string{"defaultEntropy"}},
	{"github.com/spf13/afero", "sequence of temporary file names, seeded with the time and process number", []string{"randNum", "randmu"}},
	{"cloud.google.com/go/compute/metadata", "connection pool, and answers from the network kept for the life of the process", []string{"defaultClient", "projID", "projNum", "instID", "onGCEOnce", "onGCE"}},
	{"golang.org/x/oauth2", "message logged once in each process", []string{"cancelOnce"}},
	{"golang.org/x/oauth2/google", "message logged once in each process", []string{"logOnce"}},
	{"github.com/google/uuid", "clock sequence, last time and node of time-based identifiers", []string{"timeMu", "lasttime", "clockSeq", "lastV7time", "nodeMu", "ifname", "nodeID", "interfaces"}},
	{"github.com/google/uuid", "random bytes read ahead", []string{"poolEnabled", "poolMu", "poolPos", "pool"}},
}
