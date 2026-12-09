import "@shared/theme.css";
import "./view.css";
import { boot, Skeleton } from "@shared/boot";
import { App } from "./App";

// The dashboard fills its panel (no auto-resize); the skeleton shows before
// the bridge connects.
boot("dashboard", App, { skeleton: <Skeleton lines={5} /> });
