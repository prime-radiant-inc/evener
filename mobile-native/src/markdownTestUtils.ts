// What a suite reads from a rendered markdown tree: the host elements the
// native view draws, the sources they were handed, and the links a source
// carries.
import { lexer } from "marked";
import type { ReactTestRenderer } from "react-test-renderer";

/** The markdown hosts in a rendered tree, in order. */
export function markdownSurfaces(tree: ReactTestRenderer) {
	return tree.root.findAll((node) => String(node.type) === "EnrichedMarkdownText");
}

/** The sources a rendered tree hands its markdown hosts, in order. */
export function markdownSources(tree: ReactTestRenderer): string[] {
	return markdownSurfaces(tree).map((node) => node.props.markdown as string);
}

/** The link targets a markdown source carries, walked the way the native
 * view parses them: the targets a link press receives. */
export function emittedURLs(markdown: string): string[] {
	const urls: string[] = [];
	function visit(tokens: ReturnType<typeof lexer>) {
		for (const token of tokens) {
			if (token.type === "link") urls.push(token.href);
			if ("tokens" in token && token.tokens) visit(token.tokens as ReturnType<typeof lexer>);
		}
	}
	visit(lexer(markdown));
	return urls;
}
