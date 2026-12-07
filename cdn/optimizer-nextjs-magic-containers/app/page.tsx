import Image from "next/image";
import Link from "next/link";

export default function Home() {
  return (
    <main>
      <h1>Next.js on bunny.net CDN and Optimizer</h1>
      <p>
        Images go through the CDN endpoint's pull zone, and Optimizer resizes them at the edge.
      </p>

      <h2>Responsive widths</h2>
      <p>
        Next builds a <code>srcset</code>, and Optimizer resizes the image for each{" "}
        <code>?width=</code>.
      </p>
      <Image
        src="/images/landscape.jpg"
        alt="A desk by a window, with a bunny on the computer screen"
        width={1568}
        height={822}
        sizes="(min-width: 51rem) 48rem, calc(100vw - 3rem)"
        preload
      />

      <h2>Optimizer params on src</h2>
      <p>
        <code>?aspect_ratio=1:1</code> crops to a square, and <code>quality={"{50}"}</code> overrides
        the default.
      </p>
      <div className="grid">
        <Image
          src="/images/landscape.jpg?aspect_ratio=1:1"
          alt="A desk by a window, with a bunny on the computer screen, cropped to a square"
          width={520}
          height={520}
          sizes="(min-width: 51rem) 23.5rem, calc(50vw - 2rem)"
        />
        <Image
          src="/images/landscape.jpg?aspect_ratio=1:1"
          alt="A desk by a window, with a bunny on the computer screen, cropped to a square at quality 50"
          width={520}
          height={520}
          sizes="(min-width: 51rem) 23.5rem, calc(50vw - 2rem)"
          quality={50}
        />
      </div>

      <h2>Cookies and Server Actions</h2>
      <p>
        <Link href="/cookie">Save a cookie with a Server Action</Link> through the CDN endpoint.
      </p>
    </main>
  );
}
