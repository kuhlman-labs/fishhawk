import type { AttentionItem } from '@/api/types';
import { Notice } from '@/components/ui/notice';
import { SectionTitle } from '@/components/ui/page';
import { Row } from '@/components/ui/row';
import { countWordCap, waitedFor } from '@/lib/words';
import { questionFor } from '@/now/question';

/** The decisions behind a page. An incomplete check is said, never read as "none". */
export function Waiting({ items, complete }: { items: AttentionItem[]; complete: boolean }) {
  return (
    <>
      {!complete && (
        <Notice tone="warning">
          Fishhawk couldn&apos;t check everything that waits for a person, so a decision may be
          missing here. This page checks again every 30 seconds.
        </Notice>
      )}
      {items.length > 0 && (
        <section>
          <SectionTitle>
            {items.length === 1
              ? 'One thing needs you'
              : `${countWordCap(items.length)} things need you`}
          </SectionTitle>
          <ul>
            {items.map((item) => {
              const row = questionFor(item);
              return (
                <Row
                  key={item.id}
                  to={row.to}
                  name={row.question}
                  fact={row.kind}
                  end={waitedFor(item.since)}
                  strong
                />
              );
            })}
          </ul>
        </section>
      )}
    </>
  );
}
