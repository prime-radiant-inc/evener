// A host page before the hub's first list of hosts: connecting, or why a
// refused read failed. The page keeps asking every poll.
import { useConnection } from "../ConnectionProvider";
import { GroupedPage, GroupFooter } from "../sheet/Grouped";
import { FirstLoad, SheetStatus } from "../sheet/SheetStatus";

export function HostsNotListed({ hubName, error }: { hubName: string; error: string | null }) {
	const { state, fatal } = useConnection();
	// The hub's answer replaces the wait for it. While the connection is down,
	// its own line still says what the page waits for.
	const refused = error !== null && !fatal && state === "ready";
	return (
		<GroupedPage>
			<SheetStatus />
			{refused ? null : <FirstLoad hubName={hubName} label="Loading hosts" />}
			{error ? <GroupFooter tone="danger">{`Couldn't list this hub's hosts: ${error}`}</GroupFooter> : null}
		</GroupedPage>
	);
}
