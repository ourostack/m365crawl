### Fixed

- On Windows, `sync` accepts an existing archive folder that also lets in Administrators, such as your temp folder or a new folder in your profile. A folder other users can open is still refused, and the message now names who has access and suggests a folder to use. `doctor` makes the same check.
