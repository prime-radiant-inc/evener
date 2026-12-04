// The one node:sqlite double for the async SQLite surface HubTranscriptCache
// needs. A suite gets the adapter, the raw handle, and the statements the
// store ran, so persistence assertions can read the encoded rows and the SQL
// that produced them.
import { DatabaseSync } from "node:sqlite";
import type { AsyncSQLiteDatabase, SQLiteParam } from "./hubTranscriptCache";

export interface TestDatabase {
	readonly adapter: AsyncSQLiteDatabase;
	readonly database: DatabaseSync;
	readonly statements: TestStatement[];
}

export interface TestStatement {
	readonly operation: "exec" | "all" | "first" | "run";
	readonly source: string;
}

export function openTestDatabase(): TestDatabase {
	const database = new DatabaseSync(":memory:");
	const statements: TestStatement[] = [];
	let closed = false;
	const adapter: AsyncSQLiteDatabase = {
		async execAsync(source: string): Promise<void> {
			statements.push({ operation: "exec", source });
			database.exec(source);
		},
		async getAllAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T[]> {
			statements.push({ operation: "all", source });
			return database.prepare(source).all(...params) as T[];
		},
		async getFirstAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T | null> {
			statements.push({ operation: "first", source });
			return (database.prepare(source).get(...params) ?? null) as T | null;
		},
		async runAsync(source: string, ...params: SQLiteParam[]): Promise<unknown> {
			statements.push({ operation: "run", source });
			return database.prepare(source).run(...params);
		},
		async withExclusiveTransactionAsync(task: (txn: AsyncSQLiteDatabase) => Promise<void>): Promise<void> {
			database.exec("BEGIN IMMEDIATE");
			try {
				await task(adapter);
				database.exec("COMMIT");
			} catch (error) {
				try {
					database.exec("ROLLBACK");
				} catch {
					// A failed rollback must not hide the original fault.
				}
				throw error;
			}
		},
		async closeAsync(): Promise<void> {
			if (closed) return;
			closed = true;
			database.close();
		},
	};
	return { adapter, database, statements };
}
