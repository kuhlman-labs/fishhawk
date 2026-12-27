export function FileList({ files }: { files: { path: string; note?: string }[] }) {
  if (files.length === 0) return <p>None.</p>;
  return (
    <ul>
      {files.map((file) => (
        <li
          key={`${file.path}-${file.note ?? ''}`}
          className="border-line flex items-baseline justify-between gap-4 border-t py-2"
        >
          <span className="text-code min-w-0 font-mono break-all">{file.path}</span>
          {file.note && <span className="text-small text-muted shrink-0">{file.note}</span>}
        </li>
      ))}
    </ul>
  );
}
