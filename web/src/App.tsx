import { Routes, Route } from "react-router-dom";
import Dashboard from "./pages/Dashboard";
import Providers from "./pages/Providers";
import Models from "./pages/Models";
import Audit from "./pages/Audit";

export default function App() {
  return (
    <Routes>
      <Route path="/" element={<Dashboard />} />
      <Route path="/providers" element={<Providers />} />
      <Route path="/models" element={<Models />} />
      <Route path="/audit" element={<Audit />} />
    </Routes>
  );
}
