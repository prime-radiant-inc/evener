// The transcript whiteboard keeps its line breaks: a three-line note renders
// one visual line per note line, so the mission, Now: and Next: parts stay
// separate.
export default function assert(measurement) {
  const { noteLines, visibleLines, height } = measurement.whiteboard;
  if (visibleLines !== noteLines) {
    return {
      pass: false,
      reason: `whiteboard: ${noteLines}-line note rendered ${visibleLines} visual line(s); the body no longer keeps its line breaks`,
    };
  }
  return {
    pass: true,
    reason: `whiteboard ${visibleLines}/${noteLines} visual lines (${height.toFixed(1)}px)`,
  };
}
