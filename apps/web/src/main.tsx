import { render } from "@solidjs/web";
import "./index.css";
import { App } from "./App";

const root = document.getElementById("root");
if (!root) {
  throw new Error("missing #root mount element");
}

render(() => <App />, root);
