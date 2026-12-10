package main

import (
    "archive/tar"
    "archive/zip"
    "compress/gzip"
    "fmt"
    "io"
    "os"
    "path/filepath"
    "strings"
)

// ExtractZip extracts all files and directories from a ZIP archive into the specified destination.
func ExtractZip(src, dest string) error {

    r, err := zip.OpenReader(src)
    if err != nil {
        return err
    }
    defer r.Close()

    for _, f := range r.File {

        path := filepath.Join(dest, f.Name)

        if f.FileInfo().IsDir() {
            os.MkdirAll(path, 0755)
            continue
        }

        os.MkdirAll(filepath.Dir(path), 0755)

        rc, _ := f.Open()

        out, _ := os.Create(path)

        io.Copy(out, rc)

        out.Close()
        rc.Close()
    }

    return nil
}
// ExtractTarGz extracts all files and directories from a TAR.GZ archive into the specified destination.
func ExtractTarGz(src, dest string) error {

    file, err := os.Open(src)
    if err != nil {
        return err
    }
    defer file.Close()

    gzr, err := gzip.NewReader(file)
    if err != nil {
        return err
    }
    defer gzr.Close()

    tr := tar.NewReader(gzr)

    cleanDest := filepath.Clean(dest)

    for {

        header, err := tr.Next()

        if err == io.EOF {
            break
        }

        if err != nil {
            return err
        }

        target := filepath.Join(
            cleanDest,
            header.Name,
        )

        cleanTarget := filepath.Clean(target)

        if cleanTarget != cleanDest &&
            !strings.HasPrefix(
                cleanTarget,
                cleanDest+string(os.PathSeparator),
            ) {

            return fmt.Errorf(
                "illegal archive path: %s",
                header.Name,
            )
        }

        switch header.Typeflag {

        case tar.TypeDir:

            if err := os.MkdirAll(
                cleanTarget,
                0755,
            ); err != nil {

                return err
            }

        case tar.TypeReg:

            if err := os.MkdirAll(
                filepath.Dir(cleanTarget),
                0755,
            ); err != nil {

                return err
            }

            f, err := os.Create(
                cleanTarget,
            )

            if err != nil {
                return err
            }

            if _, err := io.Copy(
                f,
                tr,
            ); err != nil {

                f.Close()
                return err
            }

            f.Close()
        }
    }

    return nil
}
