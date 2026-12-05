import { StackActions } from "@react-navigation/native";
import { openNotice } from "../board/BoardNotices";
import { requestBoardJump } from "../board/boardJump";
import type { NavigationContainerRef } from "@react-navigation/native";
import type { Notice } from "../board/notices";
import type { Routes } from "../screens";
import type { BannerTarget } from "./alertCenter";

export type OpenAlertTarget = (
	navigation: NavigationContainerRef<Routes>,
	hubId: string,
	target: Exclude<BannerTarget, { kind: "notice" }> | { kind: "notice"; notice: Notice },
) => void;

export const openAlertTarget: OpenAlertTarget = (navigation, hubId, target) => {
	switch (target.kind) {
		case "newSession":
			navigation.dispatch(StackActions.push("NewSession", { hubId, hubName: target.hubName }));
			break;
		case "session":
			navigation.dispatch(StackActions.push("Conversation", { hubId, ref: target.ref, title: target.title }));
			break;
		case "needsYou":
			navigation.dispatch(StackActions.popTo("Sessions"));
			requestBoardJump("needsYou");
			break;
		case "notice":
			openNotice(navigation, hubId, target.notice);
			break;
	}
};
