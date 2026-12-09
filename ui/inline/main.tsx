import "@shared/theme.css";
import "./view.css";
import { boot, Skeleton } from "@shared/boot";
import { App } from "./App";

// The card auto-resizes to its content; the skeleton gives the host a
// stable first size before the bridge connects.
boot("inline", App, { autoResize: true, skeleton: <Skeleton lines={3} /> });
