import { ImageRetry } from "@evener/appwire-client";
import * as SecureStore from "expo-secure-store";
import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { FlatList, Image, Pressable, ScrollView, useWindowDimensions, View } from "react-native";
import type { AttachmentRef } from "./projectedRows";
import { useConnection } from "./ConnectionProvider";
import { HubProfiles } from "./connection";
import { ModalSheet } from "./sheet/ModalSheet";
import { transcriptImageSource } from "./transcriptImageSource";
import { Copy, useColors } from "./ui";
import { Spinner } from "./sheet/Spinner";

const hubs = new HubProfiles(SecureStore);

function HubImage({ image, hubId }: { image: AttachmentRef; hubId: string }) {
	const { profiles, state } = useConnection();
	const connected = state === "ready";
	const origin = profiles.find((profile) => profile.id === hubId)?.origin;
	// biome-ignore lint/correctness/useExhaustiveDependencies: setConnected reports every later change
	const retry = useMemo(() => new ImageRetry(image.src, connected), [image.src]);
	const { phase, attempt } = useSyncExternalStore(retry.subscribe, retry.getState);
	useEffect(() => retry.setConnected(connected), [retry, connected]);
	const [source, setSource] = useState<ReturnType<typeof transcriptImageSource> | null>(null);
	const [loaded, setLoaded] = useState(false);
	// biome-ignore lint/correctness/useExhaustiveDependencies: each attempt loads anew
	useEffect(() => {
		let cancelled = false;
		setSource(null);
		setLoaded(false);
		async function load() {
			const token = image.src.startsWith("data:") ? "" : await hubs.token(hubId);
			const next = transcriptImageSource(image.src, origin ?? "", token);
			if (!cancelled) setSource(next);
		}
		void load().catch(() => {
			if (!cancelled) retry.failed();
		});
		return () => {
			cancelled = true;
		};
	}, [image.src, hubId, origin, retry, attempt]);
	return (
		<View style={{ flex: 1, alignItems: "center", justifyContent: "center" }}>
			{source && phase === "requested" ? (
				<Image
					key={attempt}
					source={source}
					resizeMode="contain"
					accessibilityLabel={image.name ?? "Attached image"}
					style={{ width: "100%", height: "100%" }}
					onLoad={() => setLoaded(true)}
					onError={() => retry.failed()}
				/>
			) : null}
			{phase !== "unavailable" && !loaded ? (
				<View
					style={{
						position: "absolute",
						inset: 0,
						alignItems: "center",
						justifyContent: "center",
					}}
				>
					<Spinner label="Loading image" />
				</View>
			) : null}
			{phase === "unavailable" ? <Copy muted>Image unavailable</Copy> : null}
		</View>
	);
}

// A row of images in the transcript (spec 8.2, "Images"): 96pt thumbnails,
// and a viewer that swipes between them.
export function TranscriptImages({ images, hubId }: { images: AttachmentRef[]; hubId: string }) {
	const colors = useColors();
	const { width } = useWindowDimensions();
	// The page the viewer shows, or null while it's closed.
	const [page, setPage] = useState<number | null>(null);
	// A page sheet is narrower than the window on iPad, so the pager pages by
	// its own measured width rather than the window's.
	const [pageWidth, setPageWidth] = useState(width);
	const pager = useRef<FlatList<AttachmentRef>>(null);
	const shown = useRef(page);
	shown.current = page;
	// Re-anchor the open page once the sheet's width settles: it starts at the
	// window width, then onLayout reports the sheet's own width.
	useEffect(() => {
		if (shown.current !== null) pager.current?.scrollToIndex({ index: shown.current, animated: false });
	}, [pageWidth]);
	// VoiceOver moves between images with a swipe up or down on the viewer
	// (the adjustable actions), as well as by paging.
	function turnTo(next: number) {
		if (next < 0 || next >= images.length) return;
		setPage(next);
		pager.current?.scrollToIndex({ index: next, animated: true });
	}
	return (
		<>
			<ScrollView horizontal showsHorizontalScrollIndicator={false} contentContainerStyle={{ gap: 8 }}>
				{images.map((image, position) => (
					<Pressable
						key={image.id}
						accessibilityRole="button"
						accessibilityLabel={`Open image ${position + 1} of ${images.length}: ${image.name ?? "attachment"}`}
						onPress={() => setPage(position)}
						style={{
							width: 96,
							height: 96,
							borderRadius: 12,
							overflow: "hidden",
							backgroundColor: colors.surface,
						}}
					>
						<HubImage image={image} hubId={hubId} />
					</Pressable>
				))}
			</ScrollView>
			{page !== null ? (
				<ModalSheet
					title={images[page]?.name ?? "Attached image"}
					accessory={
						<View style={{ alignItems: "center", paddingVertical: 6 }}>
							<Copy muted>{`${page + 1} of ${images.length}`}</Copy>
						</View>
					}
					done={{ onPress: () => setPage(null) }}
					onRequestClose={() => setPage(null)}
				>
					<FlatList
						ref={pager}
						accessible
						accessibilityRole="adjustable"
						accessibilityLabel="Images"
						accessibilityValue={{ text: `Image ${page + 1} of ${images.length}` }}
						accessibilityActions={[
							{ name: "increment", label: "Next image" },
							{ name: "decrement", label: "Previous image" },
						]}
						onAccessibilityAction={(event) => turnTo(page + (event.nativeEvent.actionName === "increment" ? 1 : -1))}
						data={images}
						keyExtractor={(image) => image.id}
						horizontal
						pagingEnabled
						onLayout={(event) => setPageWidth(event.nativeEvent.layout.width)}
						showsHorizontalScrollIndicator={false}
						initialScrollIndex={page}
						getItemLayout={(_data, index) => ({ length: pageWidth, offset: pageWidth * index, index })}
						onMomentumScrollEnd={(event) =>
							setPage(Math.round(event.nativeEvent.contentOffset.x / Math.max(1, pageWidth)))
						}
						renderItem={({ item }) => (
							<View style={{ width: pageWidth, flex: 1, padding: 16 }}>
								<HubImage image={item} hubId={hubId} />
							</View>
						)}
					/>
				</ModalSheet>
			) : null}
		</>
	);
}
