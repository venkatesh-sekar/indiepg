// Data page: the one place to look at what's in your database. "Explore" is a
// Supabase-style table browser (no SQL needed); "SQL" is the raw read-only
// query console. Both ride the same hardened read-only path server-side.

import { useSearchParams } from "react-router-dom";
import { PageHeader, ReadOnlyBadge } from "@/components/ui";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Explorer } from "@/views/Explorer";
import { SqlConsole } from "@/views/SqlConsole";

export function Data() {
  const [searchParams, setSearchParams] = useSearchParams();
  const tab = searchParams.get("tab") === "sql" ? "sql" : "explore";

  return (
    <div className="flex flex-col gap-5">
      <PageHeader
        title="Data"
        description="Browse your tables — filter, sort, and page through rows. No SQL needed (but it's one tab away)."
        actions={<ReadOnlyBadge />}
      />

      <Tabs
        value={tab}
        onValueChange={(next) =>
          setSearchParams(
            (prev) => {
              const params = new URLSearchParams(prev);
              params.set("tab", next);
              return params;
            },
            { replace: true },
          )
        }
      >
        <TabsList>
          <TabsTrigger value="explore">Explore</TabsTrigger>
          <TabsTrigger value="sql">SQL</TabsTrigger>
        </TabsList>
        <TabsContent value="explore">
          <Explorer />
        </TabsContent>
        <TabsContent value="sql">
          <div className="mx-auto w-full max-w-[1100px]">
            <SqlConsole />
          </div>
        </TabsContent>
      </Tabs>
    </div>
  );
}
