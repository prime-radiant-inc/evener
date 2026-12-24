// The native stack over the real router and navigator state: every route of the stack stays mounted, the last one is
// in front, and its header shows what the screen put there, as on Android.

import { createNavigatorFactory, NavigationProvider, StackRouter, useNavigationBuilder } from "@react-navigation/native";
import { createElement as h, useEffect } from "react";

function Screen({ descriptor, index, focused, stack }) {
  const { options, route, navigation, render } = descriptor;
  const { headerShown = true, title = route.name, headerLeft, headerRight, headerTitle, presentation = "card" } = options;
  const parts = { tintColor: undefined, canGoBack: index > 0 };
  useEffect(() => {
    stack.emit({ type: "transitionStart", data: { closing: false }, target: route.key });
    return __device.layout(() => stack.emit({ type: "transitionEnd", data: { closing: false }, target: route.key }));
  }, []);
  const header = headerShown
    ? h("Header", { title }, headerLeft?.(parts) ?? null, typeof headerTitle === "function" ? headerTitle({ children: title }) : null, headerRight?.(parts) ?? null)
    : null;
  return h("Screen", { route, navigation, index, focused, presentation }, h(NavigationProvider, { route, navigation }, header, render()));
}

function NativeStackNavigator({ id, initialRouteName, children, layout, screenListeners, screenOptions, screenLayout }) {
  const { state, descriptors, navigation, NavigationContent } = useNavigationBuilder(StackRouter, { id, initialRouteName, children, layout, screenListeners, screenOptions, screenLayout });
  return h(
    NavigationContent,
    null,
    h(
      "Stack",
      null,
      state.routes.map((route, index) => h(Screen, { key: route.key, descriptor: descriptors[route.key], index, focused: index === state.index, stack: navigation })),
    ),
  );
}

export const createNativeStackNavigator = (config) => createNavigatorFactory(NativeStackNavigator)(config);
