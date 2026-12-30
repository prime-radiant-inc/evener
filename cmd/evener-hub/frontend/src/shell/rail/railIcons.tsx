import Clock from "lucide-react/icons/clock";
import Ellipsis from "lucide-react/icons/ellipsis";
import FileSearch from "lucide-react/icons/file-search";
import PanelLeft from "lucide-react/icons/panel-left";
import PanelRight from "lucide-react/icons/panel-right";
import Plus from "lucide-react/icons/plus";
import Search from "lucide-react/icons/search";
import Server from "lucide-react/icons/server";
import Settings from "lucide-react/icons/settings";
import SlidersHorizontal from "lucide-react/icons/sliders-horizontal";
import symbolStyles from "../../styles/actionSymbol.module.css";
import { ICON_STROKE } from "../../widgets/internal/iconStroke";

// The rail's icons, drawn from the icon family's 24-unit grid (the same
// grammar as widgets/chevron, openbutton's OpenIcon and toolicon) at the
// family's one optical stroke weight. Gear/Search/Sidebar lead the header;
// TuneIcon is the rail body's organize-by control; PlusIcon is its floating
// New-session action.
//
// They replace the text glyphs the header used to render. global.css subsets
// Inter to Latin, so those code points came from whatever system fallback
// happened to have them, at whatever stroke weight it drew them - sitting
// beside the app's own SVG chevrons and open-box icon. Drawing them makes the
// weight and the size design decisions rather than a fallback font's.
//
// `aria-hidden` is spelled out on each element rather than carried in the
// shared props below: every one of these is an IconButton's icon, whose
// `label` is the button's only accessible name, and the a11y lint reads the
// attribute off the element rather than through a spread.

const RAIL_ICON = { size: 16, strokeWidth: ICON_STROKE, nonScalingStroke: true } as const;

export function WatchGlyph({ className, testId }: { className?: string; testId?: string }) {
  return <Clock {...RAIL_ICON} data-testid={testId} className={className} aria-hidden="true" focusable="false" />;
}

export function HostGlyph({ className = symbolStyles.symbol, testId }: { className?: string; testId?: string }) {
  return <Server {...RAIL_ICON} data-testid={testId} className={className} aria-hidden="true" focusable="false" />;
}

export function GearIcon() {
  return <Settings {...RAIL_ICON} className={symbolStyles.symbol} aria-hidden="true" focusable="false" />;
}

// The session list's one create verb, drawn for the floating New-session
// action.
export function PlusIcon() {
  return <Plus {...RAIL_ICON} className={symbolStyles.symbol} aria-hidden="true" focusable="false" />;
}

export function SearchIcon() {
  return <Search {...RAIL_ICON} className={symbolStyles.symbol} aria-hidden="true" focusable="false" />;
}

export function FindIcon() {
  return <FileSearch {...RAIL_ICON} className={symbolStyles.symbol} aria-hidden="true" focusable="false" />;
}

export function SidebarIcon() {
  return <PanelLeft {...RAIL_ICON} className={symbolStyles.symbol} aria-hidden="true" focusable="false" />;
}

// The trailing-panel twin of SidebarIcon (design-system.md's action-symbol
// table): the session header's Overview action and the Overview sidebar's own
// Show/Hide toggle draw this one glyph, as the Sessions rail draws SidebarIcon
// for both of its states.
export function OverviewIcon() {
  return <PanelRight {...RAIL_ICON} className={symbolStyles.symbol} aria-hidden="true" focusable="false" />;
}

export function MoreIcon() {
  return <Ellipsis {...RAIL_ICON} className={symbolStyles.symbol} aria-hidden="true" focusable="false" />;
}

// The organize-by control's mark: the cross-platform "arrange this view"
// convention (Finder's view options, Material's tune), so an icon-only control
// still reads.
export function TuneIcon() {
  return <SlidersHorizontal {...RAIL_ICON} aria-hidden="true" focusable="false" />;
}
